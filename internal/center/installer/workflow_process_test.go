package installer

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSudoCommandKeepsPayloadSeparate(t *testing.T) {
	for _, mode := range []string{"password", "cached", "nopasswd", "denied"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			sudo := `#!/bin/sh
if [ "$1" = "-S" ]; then
 if [ "$TEST_SUDO_MODE" = denied ]; then exit 1; fi
 if [ "$TEST_SUDO_MODE" = password ]; then
  IFS= read -r supplied
  [ "$supplied" = "test-password" ] || exit 1
 fi
 exit 0
fi
[ "$1" = "-n" ] || exit 2
shift
exec "$@"
`
			if err := os.WriteFile(filepath.Join(root, "sudo"), []byte(sudo), 0700); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("/bin/sh", "-c", sudoCommand("sudo -S -p '' /bin/sh -s"))
			cmd.Env = append(os.Environ(), "PATH="+root+":"+os.Getenv("PATH"), "TEST_SUDO_MODE="+mode)
			cmd.Stdin = strings.NewReader("test-password\nprintf 'payload executed'\n")
			output, err := cmd.CombinedOutput()
			if mode == "denied" {
				if err == nil || len(output) != 0 {
					t.Fatalf("denied sudo executed payload: %s, %v", output, err)
				}
			} else if err != nil || string(output) != "payload executed" {
				t.Fatalf("payload corrupted: %s, %v", output, err)
			}
		})
	}
}

// TestRemoteScriptLifecycle executes the shipped shell scripts against a
// disposable filesystem and fake Linux tools, including checksum failures and
// restoration of a running installation.
func TestRemoteScriptLifecycle(t *testing.T) {
	for _, arch := range []string{"x86_64", "aarch64", "upgrade", "commit", "unsupported", "bad-checksum"} {
		t.Run(arch, func(t *testing.T) {
			runRemoteScriptLifecycleCase(t, arch)
		})
	}
}

type remoteScriptFixture struct {
	arch, root, agent, config, work, id string
	env                                 []string
}

func runRemoteScriptLifecycleCase(t *testing.T, arch string) {
	t.Helper()
	fixture := prepareRemoteScriptFixture(t, arch)
	cmd, output := startRemoteInstaller(t, fixture)
	if arch == "unsupported" || arch == "bad-checksum" {
		assertRemoteInstallRejected(t, fixture, cmd)
		return
	}

	completeRemoteInstall(t, fixture, cmd, output)
	if arch == "commit" {
		assertRemoteCommit(t, fixture)
		return
	}

	runRemoteRollback(t, fixture)
	if arch == "upgrade" {
		assertRemoteUpgradeRestored(t, fixture)
		return
	}
	assertRemoteRollbackClean(t, fixture)
}

func prepareRemoteScriptFixture(t *testing.T, arch string) remoteScriptFixture {
	t.Helper()
	root := t.TempDir()
	bin := filepath.Join(root, "tools")
	const id = "00000000-0000-4000-8000-000000000043"
	fixture := remoteScriptFixture{
		arch: arch, root: root,
		agent: root + "/usr/local/bin/speedtest-agent", config: root + "/etc/speedtest-agent",
		work: root + "/var/tmp/speedtest-installer-" + id, id: id,
	}
	installRemoteFixtureTools(t, bin)
	writeRemoteFixtureRelease(t, fixture)
	prepareRemoteFixtureFiles(t, fixture)
	if arch == "upgrade" {
		prepareRemoteUpgradeState(t, fixture)
	}
	fixture.env = remoteFixtureEnvironment(arch, root, bin)
	return fixture
}

func installRemoteFixtureTools(t *testing.T, bin string) {
	t.Helper()
	tool := func(name, body string) {
		writeInstallerFixtureFile(t, filepath.Join(bin, name), "#!/bin/sh\nset -eu\n"+body, 0700)
	}
	tool("uname", `if [ "$1" = -s ]; then echo Linux; else echo "$TEST_ARCH"; fi`)
	tool("id", `test -f "$TEST_ROOT/user"`)
	tool("useradd", `touch "$TEST_ROOT/user"`)
	tool("userdel", `rm -f "$TEST_ROOT/user"`)
	tool("chown", "exit 0")
	tool("install", `set -- "$@"
args=
# The scripts use fixed, whitespace-free fixture paths.
while [ "$#" -gt 0 ]; do
 case "$1" in -o|-g) shift; shift;; *) args="$args '$1'"; shift;; esac
done
eval "exec /usr/bin/install $args"`)
	tool("systemctl", `case "$1" in
is-active) test -f "$TEST_ROOT/active";;
is-enabled) test -f "$TEST_ROOT/enabled";;
stop) rm -f "$TEST_ROOT/active";;
disable) rm -f "$TEST_ROOT/active" "$TEST_ROOT/enabled";;
enable) touch "$TEST_ROOT/enabled";;
restart|start) touch "$TEST_ROOT/active";;
daemon-reload) :;;
*) exit 1;;
esac`)
	tool("curl", `while [ "$1" != "-o" ]; do shift; done
out=$2; url=$3
case "$url" in
*/SHA256SUMS) cp "$TEST_ROOT/release/SHA256SUMS" "$out";;
*/speedtest-agent.service) cp "$TEST_ROOT/release/speedtest-agent.service" "$out";;
*) cp "$TEST_ROOT/release/agent" "$out";;
esac`)
	tool("runuser", `shift; shift; shift; exec "$@"`)
}

func writeRemoteFixtureRelease(t *testing.T, fixture remoteScriptFixture) {
	t.Helper()
	writeInstallerFixtureFile(t, fixture.root+"/release/agent", "#!/bin/sh\nread -r token\nprintf '%s' test-credential > "+fixture.config+"/credential\n", 0700)
	writeInstallerFixtureFile(t, fixture.root+"/release/speedtest-agent.service", "new-unit", 0600)
	sum := exec.Command("sha256sum", fixture.root+"/release/agent", fixture.root+"/release/speedtest-agent.service")
	output, err := sum.Output()
	if err != nil {
		t.Fatal(err)
	}
	sums := strings.ReplaceAll(string(output), fixture.root+"/release/agent", "speedtest-agent-linux-amd64")
	sums = strings.ReplaceAll(sums, fixture.root+"/release/speedtest-agent.service", "speedtest-agent.service")
	sums = remoteFixtureChecksums(fixture.arch, sums)
	writeInstallerFixtureFile(t, fixture.root+"/release/SHA256SUMS", sums, 0600)
}

func remoteFixtureChecksums(arch, sums string) string {
	if arch == "aarch64" {
		sums = strings.ReplaceAll(sums, "amd64", "arm64")
	}
	if arch == "bad-checksum" {
		return strings.Repeat("0", 64) + "  speedtest-agent-linux-amd64\n"
	}
	return sums
}

func prepareRemoteFixtureFiles(t *testing.T, fixture remoteScriptFixture) {
	t.Helper()
	for _, dir := range []string{fixture.root + "/usr/local/bin", fixture.root + "/etc/systemd/system"} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeInstallerFixtureFile(t, fixture.work+"/config.env", "INSTALL_ID="+fixture.id+"\nCENTER_URL_B64="+encode("https://center.test")+"\nNODE_NAME_B64="+encode("fixture")+"\n", 0600)
}

func prepareRemoteUpgradeState(t *testing.T, fixture remoteScriptFixture) {
	t.Helper()
	writeInstallerFixtureFile(t, fixture.agent, "old-binary", 0755)
	writeInstallerFixtureFile(t, fixture.config+"/credential", "old-credential", 0600)
	writeInstallerFixtureFile(t, fixture.root+"/etc/systemd/system/speedtest-agent.service", "old-unit", 0600)
	for _, name := range []string{"user", "active", "enabled"} {
		writeInstallerFixtureFile(t, fixture.root+"/"+name, "", 0600)
	}
}

func remoteFixtureEnvironment(arch, root, bin string) []string {
	env := append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "TEST_ROOT="+root, "TEST_ARCH="+arch)
	if arch == "bad-checksum" || arch == "upgrade" || arch == "commit" {
		env = append(env, "TEST_ARCH=x86_64")
	}
	return env
}

func writeInstallerFixtureFile(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func mapInstallerScript(script, root string) string {
	script = strings.ReplaceAll(script, "$BACKUP/usr", "$BACKUP/backup-usr")
	script = strings.ReplaceAll(script, "$BACKUP/etc", "$BACKUP/backup-etc")
	for _, path := range []string{"/var/tmp", "/usr/local/bin", "/etc/systemd", "/etc/speedtest-agent", "/var/lib/speedtest-agent"} {
		script = strings.ReplaceAll(script, path, root+path)
	}
	script = strings.ReplaceAll(script, "$BACKUP/backup-usr", "$BACKUP/usr")
	script = strings.ReplaceAll(script, "$BACKUP/backup-etc", "$BACKUP/etc")
	return script
}

func startRemoteInstaller(t *testing.T, fixture remoteScriptFixture) (*exec.Cmd, *strings.Builder) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-s", "--", fixture.work+"/config.env")
	cmd.Env = fixture.env
	cmd.Stdin = strings.NewReader(mapInstallerScript(installRemoteScript, fixture.root))
	var output strings.Builder
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return cmd, &output
}

func completeRemoteInstall(t *testing.T, fixture remoteScriptFixture, cmd *exec.Cmd, output *strings.Builder) {
	t.Helper()
	// The real FIFO is fed by a separate process, just as the SSH side channel.
	writer := exec.Command("/bin/sh", "-c", "while [ ! -p \"$1/token.pipe\" ]; do sleep 0.01; done; printf '%s\\n' test-token > \"$1/token.pipe\"", "writer", fixture.work)
	if err := writer.Start(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		_ = writer.Process.Kill()
		t.Fatalf("install: %v: %s", err, output.String())
	}
	if err := writer.Wait(); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(fixture.agent); err != nil || !strings.Contains(string(data), "test-credential") {
		t.Fatalf("binary missing: %v", err)
	}
	if stat, err := os.Stat(fixture.config + "/credential"); err != nil || stat.Mode().Perm() != 0600 {
		t.Fatalf("credential mode: %v", err)
	}
}

func runRemoteScript(t *testing.T, fixture remoteScriptFixture, script, arg string) ([]byte, error) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-s", "--", arg)
	cmd.Env = fixture.env
	cmd.Stdin = strings.NewReader(mapInstallerScript(script, fixture.root))
	return cmd.CombinedOutput()
}

func assertRemoteCommit(t *testing.T, fixture remoteScriptFixture) {
	t.Helper()
	if output, err := runRemoteScript(t, fixture, commitRemoteScript, fixture.id); err != nil {
		t.Fatalf("commit: %v %s", err, output)
	}
	if _, err := os.Stat(fixture.work); !os.IsNotExist(err) {
		t.Fatal("commit left temporary state")
	}
	if _, err := os.Stat(fixture.agent); err != nil {
		t.Fatal("commit removed installed binary")
	}
}

func runRemoteRollback(t *testing.T, fixture remoteScriptFixture) {
	t.Helper()
	if output, err := runRemoteScript(t, fixture, rollbackRemoteScript, fixture.id); err != nil {
		t.Fatalf("rollback: %v: %s", err, output)
	}
}

func assertRemoteUpgradeRestored(t *testing.T, fixture remoteScriptFixture) {
	t.Helper()
	for path, want := range map[string]string{
		fixture.agent: "old-binary", fixture.config + "/credential": "old-credential",
		fixture.root + "/etc/systemd/system/speedtest-agent.service": "old-unit",
	} {
		data, err := os.ReadFile(path)
		if err != nil || string(data) != want {
			t.Fatalf("upgrade rollback did not restore %s: %v", path, err)
		}
	}
	for _, name := range []string{"user", "active", "enabled"} {
		if _, err := os.Stat(fixture.root + "/" + name); err != nil {
			t.Fatalf("upgrade rollback removed prior %s", name)
		}
	}
	if _, err := os.Stat(fixture.work); !os.IsNotExist(err) {
		t.Fatal("upgrade rollback retained temporary state")
	}
}

func assertRemoteRollbackClean(t *testing.T, fixture remoteScriptFixture) {
	t.Helper()
	for _, path := range []string{
		fixture.agent, fixture.config, fixture.work, fixture.root + "/user", fixture.root + "/active",
		fixture.root + "/enabled", fixture.root + "/etc/systemd/system/speedtest-agent.service",
	} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("rollback left %s: %v", path, err)
		}
	}
}

func assertRemoteInstallRejected(t *testing.T, fixture remoteScriptFixture, cmd *exec.Cmd) {
	t.Helper()
	if err := cmd.Wait(); err == nil {
		t.Fatal("invalid platform/checksum accepted")
	}
	if _, err := os.Stat(fixture.agent); !os.IsNotExist(err) {
		t.Fatal("failure installed a binary")
	}
	if _, err := os.Stat(fixture.work); !os.IsNotExist(err) {
		t.Fatal("failure left temporary files")
	}
}

// ---------------------------------------------------------------------------
// JOOST-246: public (LibreSpeed) install profile regression.
//
// Everything below runs the real installer shell source against a disposable
// root. Provisioning PATH contains only the fixture tools directory: the
// existing fake commands plus pass-through shims for pure file/text utilities.
// curl, systemctl, runuser, timeout, useradd and friends are fakes, so no SSH,
// network, sudo, systemd or speed test is ever started. All assets are synthetic.
// ---------------------------------------------------------------------------

const (
	// Upstream pins exactly as they appear in install_remote.sh; the test copy
	// of the script swaps them for digests computed from the synthetic assets.
	upstreamLibreChecksumsPin = "1cd30f1c4a25b008f2a401ffb4d5617cf5d3b4bc9e44e873f44dd2f2fbd8b3c6"
	upstreamLibreAMD64Pin     = "89800767ac14085c78a20847ebea23340f6c14a78de0a15c2ac7db8b565c961f"
	upstreamLibreARM64Pin     = "75e51a2494d03cb35a92ddbf862b40571a25a1526f3cf3dfa8b1d5d7bc622bd9"

	publicLibreVersion = "1.0.14"
	publicLibreBaseURL = "https://github.com/librespeed/speedtest-cli/releases/download/v" + publicLibreVersion
	publicCatalogValid = "valid-synthetic-catalog\n"
	publicCatalogWrong = "wrong-synthetic-catalog\n"
)

type publicSpec struct {
	cliVersion string // version printed by the synthetic CLI; default is the pinned one
	listLies   bool   // checksums.txt lists a wrong digest for the amd64 archive
}

type publicAssets struct {
	agent, cli, archive map[string][]byte
	unit, list, sums    []byte
	pins                map[string]string
}

type publicRun struct {
	fixture remoteScriptFixture
	catalog string
	script  string
	assets  publicAssets
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func fixtureLibreArchive(t *testing.T, body string) []byte {
	t.Helper()
	var raw bytes.Buffer
	gz := gzip.NewWriter(&raw)
	tw := tar.NewWriter(gz)
	header := &tar.Header{Name: "librespeed-cli", Mode: 0755, Size: int64(len(body)), Typeflag: tar.TypeReg}
	if err := tw.WriteHeader(header); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return raw.Bytes()
}

func fixtureLibreCLI(arch, version string) string {
	return "#!/bin/sh\n# synthetic " + arch + " fixture\n" +
		"if [ \"${1:-}\" = --version ]; then printf 'librespeed-cli v" + version + "\\n'; exit 0; fi\nexit 64\n"
}

func fixturePublicAgent(arch string) string {
	return `#!/bin/sh
# synthetic ` + arch + ` agent
set -eu
case "$1" in
validate-librespeed-local-json)
 [ "$2" = --file ] || exit 2
 file=$3
 if [ "${TEST_SERVICE_USER:-}" = 1 ] && [ "$file" = "${TEST_SERVICE_DENY:-}" ]; then exit 1; fi
 IFS= read -r line < "$file"
 [ "$line" = valid-synthetic-catalog ]
 ;;
enroll)
 printf 'enroll\n' >> "$TEST_ROOT/log/enroll"
 read -r token
 printf '%s' test-credential > "$TEST_ROOT/etc/speedtest-agent/credential"
 ;;
*) exit 2;;
esac
`
}

func buildPublicAssets(t *testing.T, spec publicSpec) publicAssets {
	t.Helper()
	version := spec.cliVersion
	if version == "" {
		version = publicLibreVersion
	}
	a := publicAssets{
		agent: map[string][]byte{}, cli: map[string][]byte{}, archive: map[string][]byte{},
		pins: map[string]string{},
	}
	var list, sums strings.Builder
	for _, arch := range []string{"amd64", "arm64"} {
		a.agent[arch] = []byte(fixturePublicAgent(arch))
		a.cli[arch] = []byte(fixtureLibreCLI(arch, version))
		a.archive[arch] = fixtureLibreArchive(t, string(a.cli[arch]))
		a.pins[arch] = sha256Hex(a.archive[arch])
		listed := a.pins[arch]
		if spec.listLies && arch == "amd64" {
			listed = strings.Repeat("a", 64)
		}
		fmt.Fprintf(&list, "%s  librespeed-cli_%s_linux_%s.tar.gz\n", listed, publicLibreVersion, arch)
		fmt.Fprintf(&sums, "%s  speedtest-agent-linux-%s\n", sha256Hex(a.agent[arch]), arch)
	}
	a.unit = []byte("synthetic-unit\n")
	fmt.Fprintf(&sums, "%s  speedtest-agent.service\n", sha256Hex(a.unit))
	a.list = []byte(list.String())
	a.sums = []byte(sums.String())
	a.pins["checksums"] = sha256Hex(a.list)
	return a
}

func writePublicAssets(t *testing.T, fixture remoteScriptFixture, a publicAssets) {
	t.Helper()
	release := fixture.root + "/release/"
	for _, arch := range []string{"amd64", "arm64"} {
		writeInstallerFixtureFile(t, release+"agent-"+arch, string(a.agent[arch]), 0700)
		writeInstallerFixtureFile(t, release+"libre-"+arch+".tar.gz", string(a.archive[arch]), 0600)
	}
	writeInstallerFixtureFile(t, release+"speedtest-agent.service", string(a.unit), 0600)
	writeInstallerFixtureFile(t, release+"SHA256SUMS", string(a.sums), 0600)
	writeInstallerFixtureFile(t, release+"libre-checksums", string(a.list), 0600)
}

// installPublicFixtureTools overlays the existing fake tools with logging and
// public-profile behaviour, and adds the few shims the public path needs.
func installPublicFixtureTools(t *testing.T, fixture remoteScriptFixture) {
	t.Helper()
	bin := filepath.Join(fixture.root, "tools")
	if err := os.MkdirAll(fixture.root+"/log", 0700); err != nil {
		t.Fatal(err)
	}
	tool := func(name, body string) {
		writeInstallerFixtureFile(t, filepath.Join(bin, name), "#!/bin/sh\nset -eu\n"+body, 0700)
	}
	tool("systemctl", `printf '%s\n' "$*" >> "$TEST_ROOT/log/systemctl"
case "$1" in
is-active) test -f "$TEST_ROOT/active";;
is-enabled) test -f "$TEST_ROOT/enabled";;
stop) rm -f "$TEST_ROOT/active";;
disable) rm -f "$TEST_ROOT/active" "$TEST_ROOT/enabled";;
enable) touch "$TEST_ROOT/enabled";;
restart) if [ -n "${TEST_FAIL_RESTART:-}" ]; then exit 1; fi; touch "$TEST_ROOT/active";;
start) touch "$TEST_ROOT/active";;
daemon-reload) :;;
*) exit 1;;
esac`)
	tool("curl", `printf '%s\n' "$*" >> "$TEST_ROOT/log/net"
while [ "$1" != "-o" ]; do shift; done
out=$2; url=$3
case "$url" in
*/SHA256SUMS) src=SHA256SUMS;;
*/speedtest-agent.service) src=speedtest-agent.service;;
*/speedtest-agent-linux-amd64) src=agent-amd64;;
*/speedtest-agent-linux-arm64) src=agent-arm64;;
*/checksums.txt) src=libre-checksums;;
*_linux_amd64.tar.gz) src=libre-amd64.tar.gz;;
*_linux_arm64.tar.gz) src=libre-arm64.tar.gz;;
*) exit 22;;
esac
cp "$TEST_ROOT/release/$src" "$out"`)
	tool("runuser", `shift; shift; shift
TEST_SERVICE_USER=1; export TEST_SERVICE_USER
exec "$@"`)
	tool("timeout", `shift; exec "$@"`)
	for _, name := range []string{"awk", "base64", "cat", "chmod", "cp", "gzip", "mkdir", "mkfifo", "rm", "sed", "sha256sum", "tail", "tar", "touch"} {
		real, err := exec.LookPath(name)
		if err != nil {
			if name == "gzip" {
				continue // only needed by GNU tar
			}
			t.Skipf("host lacks %s needed for the shell fixture: %v", name, err)
		}
		tool(name, "exec '"+real+"' \"$@\"\n")
	}
}

// publicFixtureEnvironment keeps only the TEST_* fixture variables and a PATH
// holding nothing but the fixture tools directory.
func publicFixtureEnvironment(fixture remoteScriptFixture) []string {
	env := []string{"PATH=" + filepath.Join(fixture.root, "tools"), "HOME=" + fixture.root, "LC_ALL=C"}
	for _, entry := range fixture.env {
		if strings.HasPrefix(entry, "TEST_") {
			env = append(env, entry)
		}
	}
	return env
}

// pinnedPublicScript replaces exactly the three upstream pin constants with
// the computed fixture digests, then applies the usual root rewrites.
func pinnedPublicScript(t *testing.T, root string, pins map[string]string) string {
	t.Helper()
	script := installRemoteScript
	for _, pin := range []struct{ name, old, fresh string }{
		{"LIBRE_CHECKSUMS_SHA256", upstreamLibreChecksumsPin, pins["checksums"]},
		{"LIBRE_SHA256_AMD64", upstreamLibreAMD64Pin, pins["amd64"]},
		{"LIBRE_SHA256_ARM64", upstreamLibreARM64Pin, pins["arm64"]},
	} {
		old := pin.name + "=" + pin.old
		if strings.Count(script, old) != 1 {
			t.Fatalf("installer must define %s exactly once with the upstream pin", pin.name)
		}
		script = strings.Replace(script, old, pin.name+"="+pin.fresh, 1)
	}
	for _, old := range []string{upstreamLibreChecksumsPin, upstreamLibreAMD64Pin, upstreamLibreARM64Pin} {
		if strings.Contains(script, old) {
			t.Fatalf("upstream pin %s survived in the test copy", old)
		}
	}
	return mapInstallerScript(script, root)
}

func preparePublicRun(t *testing.T, machine string, spec publicSpec, catalogBody string) publicRun {
	t.Helper()
	fixture := prepareRemoteScriptFixture(t, machine)
	assets := buildPublicAssets(t, spec)
	writePublicAssets(t, fixture, assets)
	installPublicFixtureTools(t, fixture)
	catalog := fixture.root + "/srv/librespeed/servers.json"
	if catalogBody != "" {
		writeInstallerFixtureFile(t, catalog, catalogBody, 0600)
	}
	config := "INSTALL_ID=" + fixture.id + "\nCENTER_URL_B64=" + encode("https://center.test") +
		"\nNODE_NAME_B64=" + encode("fixture") + "\nPUBLIC_PROFILE=1\nLIBRESPEED_LOCAL_JSON_B64=" + encode(catalog) + "\n"
	writeInstallerFixtureFile(t, fixture.work+"/config.env", config, 0600)
	fixture.env = publicFixtureEnvironment(fixture)
	return publicRun{fixture: fixture, catalog: catalog, script: pinnedPublicScript(t, fixture.root, assets.pins), assets: assets}
}

func startPublicInstaller(t *testing.T, run publicRun) (*exec.Cmd, *strings.Builder) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-s", "--", run.fixture.work+"/config.env")
	cmd.Env = run.fixture.env
	cmd.Stdin = strings.NewReader(run.script)
	var output strings.Builder
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return cmd, &output
}

func startPublicTokenWriter(t *testing.T, fixture remoteScriptFixture) *exec.Cmd {
	t.Helper()
	writer := exec.Command("/bin/sh", "-c", `while [ ! -p "$1/token.pipe" ]; do sleep 0.01; done; printf '%s\n' test-token > "$1/token.pipe"`, "writer", fixture.work)
	if err := writer.Start(); err != nil {
		t.Fatal(err)
	}
	return writer
}

func installerExitCode(err error) int {
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode()
	}
	return -1
}

func readFixtureLog(t *testing.T, fixture remoteScriptFixture, name string) string {
	t.Helper()
	data, err := os.ReadFile(fixture.root + "/log/" + name)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func logLines(text string) []string {
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

type pathSnapshot struct {
	exists        bool
	mode          os.FileMode
	content, link string
}

func snapshotPath(t *testing.T, path string) pathSnapshot {
	t.Helper()
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return pathSnapshot{}
	}
	if err != nil {
		t.Fatal(err)
	}
	snap := pathSnapshot{exists: true, mode: info.Mode()}
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		snap.link, err = os.Readlink(path)
	case info.Mode().IsRegular():
		var data []byte
		data, err = os.ReadFile(path)
		snap.content = string(data)
	}
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

// TestPublicLibreSpeedInstallBothArchitectures runs a valid fresh public install
// per source architecture and checks artifact hash, version and rollback.
func TestPublicLibreSpeedInstallBothArchitectures(t *testing.T) {
	for _, tc := range []struct{ machine, arch string }{{"x86_64", "amd64"}, {"aarch64", "arm64"}} {
		t.Run(tc.arch, func(t *testing.T) {
			run := preparePublicRun(t, tc.machine, publicSpec{}, publicCatalogValid)
			cmd, output := startPublicInstaller(t, run)
			completeRemoteInstall(t, run.fixture, cmd, output)
			assertPublicInstalled(t, run, tc.arch)

			runRemoteRollback(t, run.fixture)
			assertRemoteRollbackClean(t, run.fixture)
			if _, err := os.Lstat(run.fixture.root + "/usr/local/bin/librespeed-cli"); !os.IsNotExist(err) {
				t.Fatalf("rollback left librespeed-cli: %v", err)
			}
		})
	}
}

func assertPublicInstalled(t *testing.T, run publicRun, arch string) {
	t.Helper()
	fixture := run.fixture
	other := map[string]string{"amd64": "arm64", "arm64": "amd64"}[arch]
	cli := fixture.root + "/usr/local/bin/librespeed-cli"

	if got := sha256Hex(run.assets.archive[arch]); got != run.assets.pins[arch] {
		t.Fatalf("fixture archive digest %s does not match computed pin %s", got, run.assets.pins[arch])
	}
	data, err := os.ReadFile(cli)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, run.assets.cli[arch]) || bytes.Equal(data, run.assets.cli[other]) {
		t.Fatalf("installed CLI is not the %s artifact", arch)
	}
	if info, err := os.Stat(cli); err != nil || info.Mode().Perm() != 0755 {
		t.Fatalf("CLI mode: %v %v", info, err)
	}
	agent, err := os.ReadFile(fixture.agent)
	if err != nil || !bytes.Equal(agent, run.assets.agent[arch]) {
		t.Fatalf("installed agent is not the %s artifact: %v", arch, err)
	}

	assertPublicInstalledRuntime(t, run)
	assertPublicInstalledState(t, run)
	assertPublicInstalledDownloads(t, run, arch)
}

func assertPublicInstalledRuntime(t *testing.T, run publicRun) {
	t.Helper()
	fixture := run.fixture
	cli := fixture.root + "/usr/local/bin/librespeed-cli"
	version := exec.Command(cli, "--version")
	version.Env = []string{}
	out, err := version.Output()
	if err != nil || string(out) != "librespeed-cli v"+publicLibreVersion+"\n" {
		t.Fatalf("installed CLI version: %q %v", out, err)
	}

	env, err := os.ReadFile(fixture.config + "/.env")
	wantEnv := "SPEEDTEST_AGENT_CENTER=https://center.test\n" +
		"SPEEDTEST_LIBRESPEED_BINARY=" + cli + "\n" + // the installer text is root-rewritten like every other path
		"SPEEDTEST_LIBRESPEED_LOCAL_JSON=" + run.catalog + "\n"
	if err != nil || string(env) != wantEnv {
		t.Fatalf("environment file: %q %v", env, err)
	}
}

func assertPublicInstalledState(t *testing.T, run publicRun) {
	t.Helper()
	fixture := run.fixture
	state, err := os.ReadFile(fixture.work + "/state")
	if err != nil || !strings.Contains(string(state), "LIBRE_MANAGED=1\n") || !strings.Contains(string(state), "HAD_LIBRE=0\n") {
		t.Fatalf("state file: %q %v", state, err)
	}
	if n := len(logLines(readFixtureLog(t, fixture, "enroll"))); n != 1 {
		t.Fatalf("expected exactly one enrollment, got %d", n)
	}
	if !strings.Contains(readFixtureLog(t, fixture, "systemctl"), "restart speedtest-agent") {
		t.Fatal("service was not restarted")
	}
}

func assertPublicInstalledDownloads(t *testing.T, run publicRun, arch string) {
	t.Helper()
	other := map[string]string{"amd64": "arm64", "arm64": "amd64"}[arch]
	var archiveLines int
	archive := "librespeed-cli_" + publicLibreVersion + "_linux_" + arch + ".tar.gz"
	for _, line := range logLines(readFixtureLog(t, run.fixture, "net")) {
		if strings.Contains(line, "http://") {
			t.Fatalf("plain http download: %s", line)
		}
		if strings.Contains(line, "_linux_"+other) {
			t.Fatalf("downloaded the wrong architecture: %s", line)
		}
		if strings.Contains(line, publicLibreBaseURL) {
			assertUpstreamTLSFlags(t, line)
		}
		if strings.Contains(line, publicLibreBaseURL+"/"+archive) {
			archiveLines++
		}
	}
	if archiveLines != 1 {
		t.Fatalf("expected one download of %s, got %d", archive, archiveLines)
	}
}

func assertUpstreamTLSFlags(t *testing.T, line string) {
	t.Helper()
	for _, flag := range []string{"--proto =https", "--proto-redir =https", "--tlsv1.2"} {
		if !strings.Contains(line, flag) {
			t.Fatalf("upstream download missing %s: %s", flag, line)
		}
	}
}

// TestPublicLibreSpeedPreflightFailures checks every refusal happens before any
// enrollment or live service command and leaves the host untouched.
func TestPublicLibreSpeedPreflightFailures(t *testing.T) {
	tamperArchive := func(name string) func(*testing.T, publicRun) {
		return func(t *testing.T, run publicRun) {
			writeInstallerFixtureFile(t, run.fixture.root+"/release/"+name, string(fixtureLibreArchive(t, "#!/bin/sh\necho tampered\n")), 0600)
		}
	}
	cases := []publicPreflightCase{
		{name: "missing-catalog", catalog: "", wantCode: 23, message: "was not found"},
		{name: "wrong-catalog", catalog: publicCatalogWrong, wantCode: 25, message: "was rejected", downloads: true},
		{name: "service-user-unreadable", catalog: publicCatalogValid, denyService: true, wantCode: 26,
			message: "not readable or valid for speedtest-agent", downloads: true},
		{name: "different-existing-catalog", catalog: publicCatalogValid, priorCatalog: true, wantCode: 24, message: "refusing to replace"},
		{name: "wrong-archive-amd64", catalog: publicCatalogValid, tamper: tamperArchive("libre-amd64.tar.gz"),
			wantCode: 27, message: "checksum mismatch for LibreSpeed CLI", downloads: true},
		{name: "wrong-archive-arm64", machine: "aarch64", catalog: publicCatalogValid, tamper: tamperArchive("libre-arm64.tar.gz"),
			wantCode: 27, message: "checksum mismatch for LibreSpeed CLI", downloads: true},
		{name: "wrong-checksum-list", catalog: publicCatalogValid,
			tamper: func(t *testing.T, run publicRun) {
				writeInstallerFixtureFile(t, run.fixture.root+"/release/libre-checksums", "tampered\n", 0600)
			},
			wantCode: 27, message: "does not match the pinned digest", downloads: true},
		{name: "checksum-list-entry-mismatch", spec: publicSpec{listLies: true}, catalog: publicCatalogValid,
			wantCode: 27, message: "checksum mismatch for LibreSpeed CLI", downloads: true},
		{name: "wrong-agent-checksum", catalog: publicCatalogValid,
			tamper: func(t *testing.T, run publicRun) {
				writeInstallerFixtureFile(t, run.fixture.root+"/release/agent-amd64", "tampered\n", 0700)
			},
			wantCode: 22, downloads: true},
		{name: "wrong-cli-version", spec: publicSpec{cliVersion: "1.0.13"}, catalog: publicCatalogValid,
			wantCode: 28, message: "expected librespeed-cli v" + publicLibreVersion, downloads: true},
	}
	for _, tool := range []string{"runuser", "timeout", "tar", "curl", "systemctl", "install"} {
		cases = append(cases, publicPreflightCase{name: "missing-tool-" + tool, catalog: publicCatalogValid, removeTool: tool, wantCode: 21})
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { runPublicPreflightCase(t, tc) })
	}
}

type publicPreflightCase struct {
	name         string
	machine      string
	spec         publicSpec
	catalog      string
	priorCatalog bool
	denyService  bool
	removeTool   string
	tamper       func(*testing.T, publicRun)
	wantCode     int
	message      string
	downloads    bool
}

func runPublicPreflightCase(t *testing.T, tc publicPreflightCase) {
	machine := tc.machine
	if machine == "" {
		machine = "x86_64"
	}
	run := preparePublicRun(t, machine, tc.spec, tc.catalog)
	priorEnv := arrangePublicPreflight(t, &run, tc)

	cmd := exec.Command("/bin/sh", "-s", "--", run.fixture.work+"/config.env")
	cmd.Env = run.fixture.env
	cmd.Stdin = strings.NewReader(run.script)
	output, err := cmd.CombinedOutput()
	if code := installerExitCode(err); code != tc.wantCode {
		t.Fatalf("exit code %d, want %d: %s", code, tc.wantCode, output)
	}
	if tc.message != "" && !strings.Contains(string(output), tc.message) {
		t.Fatalf("output %q lacks %q", output, tc.message)
	}

	assertPublicPreflightNoLiveCommands(t, run, tc)
	assertPublicPreflightHostUntouched(t, run, tc, priorEnv)
}

// arrangePublicPreflight applies the per-case host setup and returns the prior
// environment file content (empty unless the case has a prior catalog).
func arrangePublicPreflight(t *testing.T, run *publicRun, tc publicPreflightCase) string {
	fixture := run.fixture
	var priorEnv string
	if tc.priorCatalog {
		previous := fixture.root + "/srv/librespeed/previous.json"
		writeInstallerFixtureFile(t, previous, publicCatalogValid, 0600)
		priorEnv = "SPEEDTEST_AGENT_CENTER=https://center.test\nSPEEDTEST_LIBRESPEED_LOCAL_JSON=" + previous + "\n"
		writeInstallerFixtureFile(t, fixture.config+"/.env", priorEnv, 0640)
	}
	if tc.denyService {
		run.fixture.env = append(run.fixture.env, "TEST_SERVICE_DENY="+run.catalog)
	}
	if tc.removeTool != "" {
		if err := os.Remove(filepath.Join(fixture.root, "tools", tc.removeTool)); err != nil {
			t.Fatal(err)
		}
	}
	if tc.tamper != nil {
		tc.tamper(t, *run)
	}
	return priorEnv
}

func assertPublicPreflightNoLiveCommands(t *testing.T, run publicRun, tc publicPreflightCase) {
	t.Helper()
	fixture := run.fixture
	if _, err := os.Stat(fixture.root + "/log/enroll"); !os.IsNotExist(err) {
		t.Fatalf("enrollment ran on a preflight failure: %v", err)
	}
	for _, line := range logLines(readFixtureLog(t, fixture, "systemctl")) {
		if !strings.HasPrefix(line, "is-active ") && !strings.HasPrefix(line, "is-enabled ") {
			t.Errorf("live service command on preflight failure: %q", line)
		}
	}
	if !tc.downloads && readFixtureLog(t, fixture, "net") != "" {
		t.Errorf("downloads started before the preflight refusal: %s", readFixtureLog(t, fixture, "net"))
	}
}

func assertPublicPreflightHostUntouched(t *testing.T, run publicRun, tc publicPreflightCase, priorEnv string) {
	t.Helper()
	fixture := run.fixture
	paths := []string{
		fixture.agent, fixture.root + "/usr/local/bin/librespeed-cli", fixture.work, fixture.root + "/user",
		fixture.root + "/active", fixture.root + "/enabled", fixture.root + "/etc/systemd/system/speedtest-agent.service",
	}
	if !tc.priorCatalog {
		paths = append(paths, fixture.config)
	}
	for _, path := range paths {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("preflight failure left %s: %v", path, err)
		}
	}
	if tc.priorCatalog {
		if data, err := os.ReadFile(fixture.config + "/.env"); err != nil || string(data) != priorEnv {
			t.Errorf("existing environment changed: %q %v", data, err)
		}
	}
}

// TestPublicLibreSpeedRollbackRestoresPriorCLI mutates a host that already has
// an agent, unit, config and a prior librespeed-cli (file, symlink or dangling
// symlink), fails after the mutation, and requires the exact prior state back.
func TestPublicLibreSpeedRollbackRestoresPriorCLI(t *testing.T) {
	for _, prior := range []string{"file", "symlink", "dangling"} {
		for _, failure := range []string{"restart-fails", "explicit-rollback"} {
			t.Run(prior+"-"+failure, func(t *testing.T) {
				runPublicRollbackCase(t, prior, failure)
			})
		}
	}
}

func runPublicRollbackCase(t *testing.T, prior, failure string) {
	t.Helper()
	run := preparePublicRun(t, "x86_64", publicSpec{}, publicCatalogValid)
	fixture := run.fixture
	prepareRemoteUpgradeState(t, fixture)
	unit := fixture.root + "/etc/systemd/system/speedtest-agent.service"
	for path, mode := range map[string]os.FileMode{fixture.agent: 0755, unit: 0644, fixture.config + "/credential": 0600} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	cli := fixture.root + "/usr/local/bin/librespeed-cli"
	watched := map[string]string{"agent": fixture.agent, "cli": cli, "unit": unit, "credential": fixture.config + "/credential", "config": fixture.config}
	arrangePublicPriorCLI(t, run, prior, watched)
	before := snapshotPublicWatched(t, watched)

	switch failure {
	case "restart-fails":
		assertPublicRestartFailure(t, run)
	case "explicit-rollback":
		assertPublicExplicitRollback(t, run, cli, before["cli"])
	}
	assertPublicRollbackRestored(t, run, watched, before)
}

// arrangePublicPriorCLI installs the prior librespeed-cli (file, symlink or
// dangling symlink) and records any extra watched path.
func arrangePublicPriorCLI(t *testing.T, run publicRun, prior string, watched map[string]string) {
	t.Helper()
	fixture := run.fixture
	cli := fixture.root + "/usr/local/bin/librespeed-cli"
	switch prior {
	case "file":
		writeInstallerFixtureFile(t, cli, "prior-cli-file\n", 0750)
		if err := os.Chmod(cli, 0750); err != nil {
			t.Fatal(err)
		}
	case "symlink":
		target := fixture.root + "/opt/prior/librespeed-cli"
		writeInstallerFixtureFile(t, target, "prior-cli-target\n", 0750)
		if err := os.Chmod(target, 0750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, cli); err != nil {
			t.Fatal(err)
		}
		watched["target"] = target
	case "dangling":
		if err := os.Symlink(fixture.root+"/opt/missing/librespeed-cli", cli); err != nil {
			t.Fatal(err)
		}
	}
}

func snapshotPublicWatched(t *testing.T, watched map[string]string) map[string]pathSnapshot {
	t.Helper()
	before := map[string]pathSnapshot{}
	for name, path := range watched {
		before[name] = snapshotPath(t, path)
		if !before[name].exists {
			t.Fatalf("prior %s missing from fixture", name)
		}
	}
	return before
}

func assertPublicRestartFailure(t *testing.T, run publicRun) {
	t.Helper()
	fixture := run.fixture
	// Controlled failure after live files, the CLI and enrollment have changed.
	run.fixture.env = append(run.fixture.env, "TEST_FAIL_RESTART=1")
	cmd, output := startPublicInstaller(t, run)
	writer := startPublicTokenWriter(t, run.fixture)
	err := cmd.Wait()
	_ = writer.Process.Kill()
	_ = writer.Wait()
	if code := installerExitCode(err); code != 1 {
		t.Fatalf("exit code %d, want 1: %s", code, output.String())
	}
	if !strings.Contains(readFixtureLog(t, fixture, "systemctl"), "restart speedtest-agent") {
		t.Fatal("failure did not happen at the service restart")
	}
	if n := len(logLines(readFixtureLog(t, fixture, "enroll"))); n != 1 {
		t.Fatalf("expected the mutation to have reached enrollment, got %d", n)
	}
}

func assertPublicExplicitRollback(t *testing.T, run publicRun, cli string, priorCLI pathSnapshot) {
	t.Helper()
	cmd, output := startPublicInstaller(t, run)
	completeRemoteInstall(t, run.fixture, cmd, output)
	if got := snapshotPath(t, cli); got == priorCLI {
		t.Fatal("install did not replace the prior CLI")
	}
	if data, err := os.ReadFile(cli); err != nil || !bytes.Equal(data, run.assets.cli["amd64"]) {
		t.Fatalf("installed CLI is not the staged artifact: %v", err)
	}
	runRemoteRollback(t, run.fixture)
}

func assertPublicRollbackRestored(t *testing.T, run publicRun, watched map[string]string, before map[string]pathSnapshot) {
	t.Helper()
	fixture := run.fixture
	for name, path := range watched {
		if got := snapshotPath(t, path); got != before[name] {
			t.Errorf("%s not restored: got %+v, want %+v", name, got, before[name])
		}
	}
	for _, name := range []string{"user", "active", "enabled"} {
		if _, err := os.Stat(fixture.root + "/" + name); err != nil {
			t.Errorf("prior %s not restored: %v", name, err)
		}
	}
	if _, err := os.Stat(fixture.work); !os.IsNotExist(err) {
		t.Error("temporary state retained")
	}
}
