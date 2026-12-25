package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/jooservices/speedtest/internal/agent/engine"
	"github.com/jooservices/speedtest/internal/shared/agentid"
)

func enrollServer(t *testing.T, nodeID, credential string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"success":true,"code":201,"message":"enrolled","data":{"nodeId":"` + nodeID + `","credential":"` + credential + `","config":{}},"meta":{},"errors":null}`))
	}))
}

func writeCredential(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write credential: %v", err)
	}
	// Creation is filtered by umask. Set the exact mode required by the test afterwards.
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != mode {
		t.Fatalf("credential fixture mode = %04o, want %04o", got, mode)
	}
}

func writeConfig(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

func TestRunNoArgs(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), nil, &stdout, &stderr); code != 2 {
		t.Fatalf("run() = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "usage:") {
		t.Fatalf("stderr = %q, want usage", stderr.String())
	}
}

func TestRunUnknownCommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"bogus"}, &stdout, &stderr); code != 2 {
		t.Fatalf("run() = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), `unknown command "bogus"`) {
		t.Fatalf("stderr = %q, want unknown command", stderr.String())
	}
}

func TestAC1RunVersion(t *testing.T) {
	version = "9.8.7"
	t.Cleanup(func() { version = "dev" })

	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"version"}, &stdout, &stderr); code != 0 {
		t.Fatalf("run() = %d, want 0", code)
	}
	if got := stdout.String(); got != "speedtest-agent 9.8.7\n" {
		t.Fatalf("stdout = %q, want speedtest-agent 9.8.7", got)
	}
}

func TestAC2RunVersionJSON(t *testing.T) {
	oldVersion := version
	version = "9.8.7"
	t.Cleanup(func() { version = oldVersion })
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"version", "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("run() = %d, stderr = %q", code, stderr.String())
	}
	var got map[string]string
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	want := map[string]string{"name": "speedtest-agent", "version": "9.8.7", "platform": runtime.GOOS + "/" + runtime.GOARCH, "identifier": agentid.Current("9.8.7")}
	if !reflect.DeepEqual(got, want) || !strings.HasSuffix(stdout.String(), "\n") {
		t.Fatalf("stdout = %q, want fields %v and newline", stdout.String(), want)
	}
}

func TestAC4BuiltVersionBinaryAndREADME(t *testing.T) {
	assertVersionREADME(t)
	assertBuiltVersionBinary(t)
}

func assertVersionREADME(t *testing.T) {
	t.Helper()
	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	var textDocumented, jsonDocumented bool
	for _, line := range strings.Split(string(readme), "\n") {
		if strings.HasPrefix(line, "agent version ") && !strings.HasPrefix(line, "agent version --json") {
			textDocumented = true
		}
		if strings.HasPrefix(line, "agent version --json ") {
			jsonDocumented = true
		}
	}
	if !textDocumented || !jsonDocumented {
		t.Fatal("README must document both agent version commands")
	}
}

func assertBuiltVersionBinary(t *testing.T) {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "agent")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build agent: %v: %s", err, output)
	}
	plain := exec.CommandContext(t.Context(), binary, "version")
	if output, err := plain.Output(); err != nil || string(output) != "speedtest-agent dev\n" {
		t.Fatalf("built agent text version: %q, %v", output, err)
	}
	command := exec.CommandContext(t.Context(), binary, "version", "--json")
	output, err := command.Output()
	if err != nil {
		t.Fatalf("built agent JSON version: %v", err)
	}
	var got map[string]string
	if err := json.Unmarshal(output, &got); err != nil {
		t.Fatalf("built agent JSON: %v: %q", err, output)
	}
	want := map[string]string{"name": "speedtest-agent", "version": "dev", "platform": runtime.GOOS + "/" + runtime.GOARCH, "identifier": agentid.Current("dev")}
	if !reflect.DeepEqual(got, want) || !bytes.HasSuffix(output, []byte("\n")) {
		t.Fatalf("built agent JSON = %q, want %v with newline", output, want)
	}
}

func TestAC3RunVersionInvalidArguments(t *testing.T) {
	for _, args := range [][]string{{"--unknown"}, {"extra"}, {"--json=invalid"}, {"--json", "extra"}} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(context.Background(), append([]string{"version"}, args...), &stdout, &stderr)
			if code != 2 || stdout.Len() != 0 || stderr.Len() == 0 {
				t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
			}
		})
	}
}

type versionErrorWriter struct{}

func (versionErrorWriter) Write([]byte) (int, error) { return 0, os.ErrClosed }

func TestAC2RunVersionJSONWriteError(t *testing.T) {
	var stderr bytes.Buffer
	if code := run(context.Background(), []string{"version", "--json"}, versionErrorWriter{}, &stderr); code != 1 || !strings.Contains(stderr.String(), "could not write JSON") {
		t.Fatalf("code = %d, stderr = %q", code, stderr.String())
	}
}

func TestRunEnrollSuccess(t *testing.T) {
	version = "1.2.3"
	t.Cleanup(func() { version = "dev" })

	credential := "super-secret-credential"
	s := enrollServer(t, "node-1", credential)
	defer s.Close()

	credPath := filepath.Join(t.TempDir(), "credential")
	t.Setenv("SPEEDTEST_AGENT_CREDENTIAL", credPath)

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{
		"enroll",
		"--center", s.URL,
		"--token", "one-time-token",
		"--name", "viettel-fast-50",
	}, &stdout, &stderr)

	if code != 0 {
		t.Fatalf("run() = %d, stderr = %q, want 0", code, stderr.String())
	}
	out := stdout.String() + stderr.String()
	if strings.Contains(out, credential) {
		t.Fatalf("output = %q, must never log the credential", out)
	}
	if strings.Contains(out, "one-time-token") {
		t.Fatalf("output = %q, must never log the token", out)
	}
	if !strings.Contains(stdout.String(), `enrolled node "viettel-fast-50" (node-1)`) {
		t.Fatalf("stdout = %q, want enrolled message", stdout.String())
	}

	data, err := os.ReadFile(credPath)
	if err != nil {
		t.Fatalf("read credential file: %v", err)
	}
	if string(data) != credential {
		t.Fatalf("credential file = %q, want %q", string(data), credential)
	}
	info, err := os.Stat(credPath)
	if err != nil {
		t.Fatalf("stat credential: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("credential mode = %04o, want 0600", mode)
	}
}

func TestRunEnrollReadsTokenFromStandardInput(t *testing.T) {
	version = "1.2.3"
	t.Cleanup(func() { version = "dev" })
	const token = "one-time-token-from-stdin"
	const credential = "stdin-enrolled-credential"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Token string `json:"token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode enroll body: %v", err)
		}
		if body.Token != token {
			t.Errorf("enroll token = %q, want stdin token", body.Token)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"success":true,"code":201,"message":"enrolled","data":{"nodeId":"node-stdin","credential":"` + credential + `","config":{}},"meta":{},"errors":null}`))
	}))
	defer server.Close()

	credentialPath := filepath.Join(t.TempDir(), "credential")
	t.Setenv("SPEEDTEST_AGENT_CREDENTIAL", credentialPath)
	var stdout, stderr bytes.Buffer
	code := runEnrollWithInput(context.Background(), []string{
		"--center", server.URL, "--token-stdin", "--name", "stdin-node",
	}, strings.NewReader(token+"\n"), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("runEnrollWithInput() = %d, stderr=%q", code, stderr.String())
	}
	if strings.Contains(stdout.String()+stderr.String(), token) {
		t.Fatal("enrollment token was written to command output")
	}
	stored, err := os.ReadFile(credentialPath)
	if err != nil || string(stored) != credential {
		t.Fatalf("stored credential = %q, err=%v", stored, err)
	}
}

func TestRunEnrollBadCenter(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{
		"enroll", "--center", "not-a-url", "--token", "t", "--name", "n",
	}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("run() = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "--center must be an absolute http or https URL") {
		t.Fatalf("stderr = %q, want center error", stderr.String())
	}
}

func TestRunEnrollServerError(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"detail":"invalid token"}`))
	}))
	defer s.Close()

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{
		"enroll", "--center", s.URL, "--token", "t", "--name", "n",
	}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("run() = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "invalid token") {
		t.Fatalf("stderr = %q, want the server error", stderr.String())
	}
}

func TestRunEnrollUnexpectedArgs(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"enroll", "extra"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("run() = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "unexpected arguments") {
		t.Fatalf("stderr = %q, want unexpected arguments", stderr.String())
	}
}

func TestRunEnrollStoreError(t *testing.T) {
	s := enrollServer(t, "n", "c")
	defer s.Close()

	parentFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(parentFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	t.Setenv("SPEEDTEST_AGENT_CREDENTIAL", filepath.Join(parentFile, "credential"))

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{
		"enroll", "--center", s.URL, "--token", "t", "--name", "n",
	}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("run() = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "agent enroll:") {
		t.Fatalf("stderr = %q, want an enroll error", stderr.String())
	}
}

func TestRunAgentInvalidConfig(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	writeConfig(t, configPath, "expected_download_mbps: -1\n")
	t.Setenv("SPEEDTEST_AGENT_CONFIG", configPath)
	t.Setenv("SPEEDTEST_AGENT_CREDENTIAL", filepath.Join(t.TempDir(), "credential"))

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"run"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("run() = %d, want 1", code)
	}
	if !strings.Contains(stdout.String(), "invalid configuration") {
		t.Fatalf("stdout = %q, want invalid configuration log", stdout.String())
	}
}

func TestRunAgentWorldReadableCredential(t *testing.T) {
	dir := t.TempDir()
	writeConfig(t, filepath.Join(dir, "config.yaml"), "name: n\n")
	credPath := filepath.Join(dir, "credential")
	writeCredential(t, credPath, "secret", 0o644)

	t.Setenv("SPEEDTEST_AGENT_CONFIG", filepath.Join(dir, "config.yaml"))
	t.Setenv("SPEEDTEST_AGENT_CREDENTIAL", credPath)

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"run"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("run() = %d, want 1", code)
	}
	if !strings.Contains(stdout.String(), "invalid credential") {
		t.Fatalf("stdout = %q, want invalid credential log", stdout.String())
	}
}

func TestRunAgentSuccess(t *testing.T) {
	t.Setenv("SPEEDTEST_SPOOL_DIR", filepath.Join(t.TempDir(), "spool"))
	version = "1.2.3"
	t.Cleanup(func() { version = "dev" })

	dir := t.TempDir()
	writeConfig(t, filepath.Join(dir, "config.yaml"), "name: viettel-fast-50\nexpected_download_mbps: 300\n")
	credPath := filepath.Join(dir, "credential")
	writeCredential(t, credPath, "secret", 0o600)

	t.Setenv("SPEEDTEST_AGENT_CONFIG", filepath.Join(dir, "config.yaml"))
	t.Setenv("SPEEDTEST_AGENT_CREDENTIAL", credPath)
	t.Setenv("SPEEDTEST_AGENT_CENTER", "http://127.0.0.1:1")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var stdout, stderr bytes.Buffer
	code := run(ctx, []string{"run"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("run() = %d, want 0", code)
	}
	if strings.Contains(stdout.String(), "secret") {
		t.Fatalf("stdout = %q, must never log the credential", stdout.String())
	}

	msgs := parseLogMessages(t, stdout.String())
	if !containsMsg(msgs, "agent started") {
		t.Fatalf("logs = %q, want agent started", stdout.String())
	}
	if !strings.Contains(stdout.String(), `"network_path":"default route"`) {
		t.Fatalf("logs = %q, want default route status", stdout.String())
	}
	if !containsMsg(msgs, "agent stopped") {
		t.Fatalf("logs = %q, want agent stopped", stdout.String())
	}
}

func TestRunAgentMissingInterfaceFailsClearly(t *testing.T) {
	dir := t.TempDir()
	writeConfig(t, filepath.Join(dir, "config.yaml"), "name: n\nnetwork_interface: missing0\n")
	credPath := filepath.Join(dir, "credential")
	writeCredential(t, credPath, "secret", 0o600)
	t.Setenv("SPEEDTEST_AGENT_CONFIG", filepath.Join(dir, "config.yaml"))
	t.Setenv("SPEEDTEST_AGENT_CREDENTIAL", credPath)

	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"run"}, &stdout, &stderr); code != 1 {
		t.Fatalf("run() = %d, want 1", code)
	}
	if !strings.Contains(stdout.String(), "invalid network path") || !strings.Contains(stdout.String(), "missing0") || !strings.Contains(stdout.String(), "does not exist") {
		t.Fatalf("stdout = %q, want clear missing-interface error", stdout.String())
	}
}

func TestRunAgentMissingCenter(t *testing.T) {
	dir := t.TempDir()
	writeConfig(t, filepath.Join(dir, "config.yaml"), "name: n\n")
	credPath := filepath.Join(dir, "credential")
	writeCredential(t, credPath, "secret", 0o600)

	t.Setenv("SPEEDTEST_AGENT_CONFIG", filepath.Join(dir, "config.yaml"))
	t.Setenv("SPEEDTEST_AGENT_CREDENTIAL", credPath)
	t.Setenv("SPEEDTEST_AGENT_CENTER", "")

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"run"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("run() = %d, want 1", code)
	}
	if !strings.Contains(stdout.String(), "invalid center URL") {
		t.Fatalf("stdout = %q, want invalid center URL log", stdout.String())
	}
}

func TestRunAgentUnexpectedArgs(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"run", "extra"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("run() = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "unexpected arguments") {
		t.Fatalf("stderr = %q, want unexpected arguments", stderr.String())
	}
}

func TestRunUninstall(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	credPath := filepath.Join(dir, "credential")
	writeConfig(t, configPath, "name: n\n")
	writeCredential(t, credPath, "secret", 0o600)

	t.Setenv("SPEEDTEST_AGENT_CONFIG", configPath)
	t.Setenv("SPEEDTEST_AGENT_CREDENTIAL", credPath)

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"uninstall"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("run() = %d, want 0", code)
	}
	if _, err := os.Stat(configPath); !os.IsNotExist(err) {
		t.Fatalf("config still present: %v", err)
	}
	if _, err := os.Stat(credPath); !os.IsNotExist(err) {
		t.Fatalf("credential still present: %v", err)
	}
	if !strings.Contains(stdout.String(), "uninstalled") {
		t.Fatalf("stdout = %q, want uninstalled message", stdout.String())
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("override directory was removed, want it to survive: %v", err)
	}
}

func TestRunUninstallRemovesAgentDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "speedtest-agent")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("Mkdir() error = %v", err)
	}
	configPath := filepath.Join(dir, "config.yaml")
	credPath := filepath.Join(dir, "credential")
	writeConfig(t, configPath, "name: n\n")
	writeCredential(t, credPath, "secret", 0o600)

	t.Setenv("SPEEDTEST_AGENT_CONFIG", configPath)
	t.Setenv("SPEEDTEST_AGENT_CREDENTIAL", credPath)

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"uninstall"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("run() = %d, want 0", code)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("agent directory still present, want it removed: %v", err)
	}
}

func TestRunUninstallRemoveFailure(t *testing.T) {
	dir := t.TempDir()
	nonEmptyDir := filepath.Join(dir, "busy")
	if err := os.MkdirAll(nonEmptyDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(nonEmptyDir, "file"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	t.Setenv("SPEEDTEST_AGENT_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("SPEEDTEST_AGENT_CREDENTIAL", nonEmptyDir)

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"uninstall"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("run() = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "agent uninstall: remove") {
		t.Fatalf("stderr = %q, want a remove error", stderr.String())
	}
}

func parseLogMessages(t *testing.T, output string) []string {
	t.Helper()
	var msgs []string
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line %q is not JSON: %v", line, err)
		}
		if msg, ok := rec["msg"].(string); ok {
			msgs = append(msgs, msg)
		}
	}
	return msgs
}

func containsMsg(msgs []string, want string) bool {
	for _, m := range msgs {
		if m == want {
			return true
		}
	}
	return false
}

func TestRepairEnrollmentPreservesValidCredential(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusUnauthorized, http.StatusServiceUnavailable, http.StatusFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var enrolled bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/agent/config" {
					if r.Header.Get("Authorization") != "Bearer test-existing-credential" {
						t.Error("missing existing bearer")
					}
					if status == http.StatusFound {
						w.Header().Set("Location", "http://other.test")
					}
					w.WriteHeader(status)
					return
				}
				enrolled = true
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(201)
				_, _ = w.Write([]byte(`{"success":true,"code":201,"message":"enrolled","data":{"nodeId":"node","credential":"new-test-credential","config":{}},"meta":{},"errors":null}`))
			}))
			defer server.Close()
			path := filepath.Join(t.TempDir(), "credential")
			writeCredential(t, path, "test-existing-credential", 0600)
			t.Setenv("SPEEDTEST_AGENT_CREDENTIAL", path)
			var stdout, stderr bytes.Buffer
			code := runEnrollWithInput(context.Background(), []string{"--center", server.URL, "--token-stdin", "--repair", "--name", "fixture"}, strings.NewReader("test-enrollment-token\n"), &stdout, &stderr)
			switch status {
			case http.StatusOK:
				data, _ := os.ReadFile(path)
				if code != 0 || enrolled || string(data) != "test-existing-credential" {
					t.Fatalf("valid enrollment changed: %d %t %s", code, enrolled, data)
				}
			case http.StatusUnauthorized:
				data, _ := os.ReadFile(path)
				if code != 0 || !enrolled || string(data) != "new-test-credential" {
					t.Fatalf("invalid enrollment not repaired: %d %s", code, stderr.String())
				}
			default:
				if code != 1 || enrolled {
					t.Fatalf("transient failure must preserve credential: %d %t", code, enrolled)
				}
			}
			if strings.Contains(stdout.String()+stderr.String(), "test-enrollment-token") || strings.Contains(stdout.String()+stderr.String(), "test-existing-credential") {
				t.Fatal("credential leaked")
			}
		})
	}
}

const catalogFixture = "[{\"id\":7,\"name\":\"Operator fixture\",\"server\":\"http://127.0.0.1:22561/test/\",\"dlURL\":\"down\",\"ulURL\":\"up\",\"pingURL\":\"ping\",\"getIpURL\":\"ip\"}]"

func TestValidateLocalCatalogCommand(t *testing.T) {
	t.Setenv("SPEEDTEST_LIBRESPEED_SERVER_JSON", "")
	dir := t.TempDir()
	good := filepath.Join(dir, "good.json")
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(good, []byte(catalogFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte("{\"secret-marker\":"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertValidateCatalogUsageErrors(t, good)
	if engine.DefaultName != "" {
		if code, _ := runValidateCatalog("--file", good); code != 1 {
			t.Fatalf("private build: code = %d, want 1", code)
		}
		return
	}
	assertValidateCatalogPublic(t, dir, good, bad)
}

func runValidateCatalog(args ...string) (int, string) {
	var stdout, stderr bytes.Buffer
	argv := append([]string{"validate-librespeed-local-json"}, args...)
	code := run(context.Background(), argv, &stdout, &stderr)
	return code, stdout.String() + stderr.String()
}

func assertValidateCatalogUsageErrors(t *testing.T, good string) {
	t.Helper()
	if code, _ := runValidateCatalog(); code != 2 {
		t.Fatalf("missing --file: code = %d, want 2", code)
	}
	if code, _ := runValidateCatalog("--file", "relative.json"); code != 2 {
		t.Fatalf("relative path: code = %d, want 2", code)
	}
	if code, _ := runValidateCatalog("--file", good, "extra"); code != 2 {
		t.Fatalf("extra argument: code = %d, want 2", code)
	}
}

func assertValidateCatalogPublic(t *testing.T, dir, good, bad string) {
	t.Helper()
	if code, out := runValidateCatalog("--file", good); code != 0 || strings.Contains(out, "Operator fixture") {
		t.Fatalf("valid catalog: code = %d, output = %q", code, out)
	}
	if code, _ := runValidateCatalog("--file", filepath.Join(dir, "missing.json")); code != 1 {
		t.Fatalf("missing file: code = %d, want 1", code)
	}
	if code, out := runValidateCatalog("--file", bad); code != 1 || strings.Contains(out, "secret-marker") {
		t.Fatalf("malformed catalog: code = %d, output = %q", code, out)
	}
}
