//go:build speedtest_public

package engine

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const publicFixtureServers = "[{\"id\":7,\"name\":\"Operator fixture\",\"server\":\"http://127.0.0.1:22561/test/\",\"dlURL\":\"down\",\"ulURL\":\"up\",\"pingURL\":\"ping\",\"getIpURL\":\"ip\"}]"

func TestPublicEngineRequiresExplicitLocalCatalog(t *testing.T) {
	t.Setenv("SPEEDTEST_LIBRESPEED_LOCAL_JSON", "")
	t.Setenv("SPEEDTEST_LIBRESPEED_SERVER_JSON", "")
	for _, name := range []string{"", "ookla", "speedtestcli", "unknown"} {
		if _, err := NewConfigured(name, 0); err == nil {
			t.Errorf("public config accepted engine %q", name)
		}
	}
	if _, err := NewConfigured("librespeed", 0); err == nil {
		t.Fatal("public config accepted a missing local catalog")
	}
	t.Setenv("SPEEDTEST_LIBRESPEED_SERVER_JSON", "https://example.invalid/fixture.json")
	if _, err := NewConfigured("librespeed", 0); err == nil || !strings.Contains(err.Error(), "requires a local") {
		t.Fatal("public config accepted a remote catalog")
	}
}

func TestPublicEngineRejectsInvalidLocalCatalog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "servers.json")
	t.Setenv("SPEEDTEST_LIBRESPEED_LOCAL_JSON", path)
	t.Setenv("SPEEDTEST_LIBRESPEED_SERVER_JSON", "")
	cases := map[string]string{
		"empty":            "[]",
		"duplicate IDs":    strings.TrimSuffix(publicFixtureServers, "]") + "," + strings.TrimPrefix(publicFixtureServers, "["),
		"missing path":     strings.Replace(publicFixtureServers, "\"down\"", "\"\"", 1),
		"nonrelative path": strings.Replace(publicFixtureServers, "\"down\"", "\"https://example.invalid/down\"", 1),
		"relative parent":  strings.Replace(publicFixtureServers, "\"down\"", "\"../down\"", 1),
		"oversized":        strings.Repeat(" ", maxOutput) + publicFixtureServers,
	}
	for name, contents := range cases {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := NewConfigured("librespeed", 0); err == nil {
				t.Fatal("public config accepted an invalid catalog")
			}
		})
	}
}

func TestPublicEngineUsesTheValidatedCatalog(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	argsPath := filepath.Join(dir, "args")
	payloadPath := filepath.Join(dir, "stdin")
	reportPath := filepath.Join(dir, "report")
	if err := os.WriteFile(path, []byte(publicFixtureServers), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reportPath, librespeedFixture(t), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SPEEDTEST_LIBRESPEED_LOCAL_JSON", path)
	t.Setenv("SPEEDTEST_LIBRESPEED_SERVER_JSON", "")
	t.Setenv("ARGS_FILE", argsPath)
	t.Setenv("STDIN_FILE", payloadPath)
	t.Setenv("REPORT_FILE", reportPath)
	t.Setenv("SPEEDTEST_LIBRESPEED_BINARY", script(t, "printf '%s\n' \"$@\" > \"$ARGS_FILE\"\ncat > \"$STDIN_FILE\"\ncat \"$REPORT_FILE\"\n"))
	configured, err := NewConfigured("librespeed", 3)
	if err != nil {
		t.Fatal(err)
	}
	runner := configured.(*LibreSpeed)
	servers, err := runner.ListServers(t.Context(), Options{})
	if err != nil || len(servers) != 1 || servers[0].ID != 7 {
		t.Fatalf("unexpected cached server list: %v %v", servers, err)
	}
	servers[0].ID = 23
	_, err = runner.Run(t.Context(), Options{ServerID: 23})
	var runErr *RunError
	if !errors.As(err, &runErr) || runErr.Class != ServerUnavailable {
		t.Fatalf("expected unavailable unlisted target, got %v", err)
	}
	if _, err := os.Stat(argsPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("CLI ran for an unlisted target")
	}
	if err := os.WriteFile(path, []byte("[]"), 0o600); err != nil {
		t.Fatal(err)
	}
	report, err := runner.Run(t.Context(), Options{ServerID: 7})
	if err != nil || report.Server == nil || report.Server.ID != 7 {
		t.Fatalf("pinned fixture run failed: %v", err)
	}
	argv, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"--json", "--concurrent", "3", "--local-json", "-", "--no-icmp", "--server", "7"}; !slices.Equal(strings.Split(strings.TrimSpace(string(argv)), "\n"), want) {
		t.Fatalf("unexpected CLI arguments: %q", argv)
	}
	payload, err := os.ReadFile(payloadPath)
	if err != nil || string(payload) != publicFixtureServers {
		t.Fatalf("CLI did not receive the immutable catalog: %v", err)
	}
}

func TestPublicValidateLocalServersUsesRealParser(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	t.Setenv("SPEEDTEST_LIBRESPEED_SERVER_JSON", "")

	if err := ValidateLocalServers(filepath.Join(dir, "missing.json")); err == nil {
		t.Fatalf("missing path: got %v", err)
	}

	t.Setenv("SPEEDTEST_LIBRESPEED_LOCAL_JSON", path)
	if err := os.WriteFile(path, []byte("{\"secret-marker\":"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ValidateLocalServers(path); err == nil || strings.Contains(err.Error(), "secret-marker") {
		t.Fatalf("malformed catalog: got %v", err)
	}

	if err := os.WriteFile(path, []byte(publicFixtureServers), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ValidateLocalServers(path); err != nil {
		t.Fatalf("valid catalog rejected: %v", err)
	}
	t.Setenv("SPEEDTEST_LIBRESPEED_BINARY", script(t, "exit 0\n"))
	if _, err := NewConfigured("librespeed", 0); err != nil {
		t.Fatalf("public prepared config rejected a validated catalog: %v", err)
	}
}
