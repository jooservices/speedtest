// Command agent is the speed-test node. It can be enrolled once against a
// command center, then run as a background service. A node knows only its own
// configuration and never what it is attached to.
//
// Commands: enroll, run, version, uninstall. The credential and enrollment
// token are secrets and are never logged.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/joho/godotenv"
	"github.com/jooservices/speedtest/internal/shared/agentid"

	agentconfig "github.com/jooservices/speedtest/internal/agent/config"
	"github.com/jooservices/speedtest/internal/agent/engine"
	"github.com/jooservices/speedtest/internal/agent/enroll"
	"github.com/jooservices/speedtest/internal/agent/netpath"
	"github.com/jooservices/speedtest/internal/agent/runloop"
	"github.com/jooservices/speedtest/internal/shared/errtrack"
)

// version is the agent version, overridable at build time with
// -ldflags "-X main.version=1.2.3".
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run dispatches the CLI subcommand and returns the process exit code.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}
	switch args[0] {
	case "version":
		return runVersion(args[1:], stdout, stderr)
	case "enroll":
		return runEnroll(ctx, args[1:], stdout, stderr)
	case "run":
		return runAgent(ctx, args[1:], stdout, stderr)
	case "uninstall":
		return runUninstall(args[1:], stdout, stderr)
	case "update-apply":
		return runUpdateApply(ctx, args[1:], stdout, stderr)
	case "validate-librespeed-local-json":
		return runValidateLocalCatalog(args[1:], stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "agent: unknown command %q\n\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "usage: agent <command> [options]")
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "commands:")
	_, _ = fmt.Fprintln(w, "  enroll --center <url> --token <token> --name <name> [--host <host>]")
	_, _ = fmt.Fprintln(w, "      enroll this node once and store its credential")
	_, _ = fmt.Fprintln(w, "  run")
	_, _ = fmt.Fprintln(w, "      run the node as a background service")
	_, _ = fmt.Fprintln(w, "  version [--json]")
	_, _ = fmt.Fprintln(w, "      print the agent version")
	_, _ = fmt.Fprintln(w, "  update-apply")
	_, _ = fmt.Fprintln(w, "      install, confirm or roll back a self-update (run by the service unit as root)")
	_, _ = fmt.Fprintln(w, "  uninstall [--all]")
	_, _ = fmt.Fprintln(w, "      remove the agent configuration and credential; with --all also the service, binary and state")
	_, _ = fmt.Fprintln(w, "  validate-librespeed-local-json --file <absolute path>")
	_, _ = fmt.Fprintln(w, "      read-only check of a LibreSpeed server list with the public parser")
}

func runVersion(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOutput := fs.Bool("json", false, "print build identity as JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "agent version: unexpected arguments:", fs.Args())
		return 2
	}
	if !*jsonOutput {
		_, _ = fmt.Fprintf(stdout, "speedtest-agent %s\n", version)
		return 0
	}
	identity := struct {
		Name       string `json:"name"`
		Version    string `json:"version"`
		Platform   string `json:"platform"`
		Identifier string `json:"identifier"`
	}{"speedtest-agent", version, runtime.GOOS + "/" + runtime.GOARCH, agentid.Current(version)}
	if err := json.NewEncoder(stdout).Encode(identity); err != nil {
		_, _ = fmt.Fprintln(stderr, "agent version: could not write JSON:", err)
		return 1
	}
	return 0
}

func runEnroll(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return runEnrollWithInput(ctx, args, os.Stdin, stdout, stderr)
}

// enrollOptions are the validated arguments of `agent enroll`.
type enrollOptions struct {
	center            *url.URL
	token, name, host string
	repair            bool
}

// parseEnrollFlags reads and validates the command line (and the token from stdin when asked). A non-zero second
// result is the exit code to return; the reason has already been written to stderr.
func parseEnrollFlags(args []string, stdin io.Reader, stderr io.Writer) (enrollOptions, int) {
	fs := flag.NewFlagSet("enroll", flag.ContinueOnError)
	fs.SetOutput(stderr)
	center := fs.String("center", "", "command-center URL")
	token := fs.String("token", "", "one-time enrollment token")
	tokenStdin := fs.Bool("token-stdin", false, "read the one-time enrollment token from standard input")
	repair := fs.Bool("repair", false, "keep an existing valid credential; replace a missing or rejected credential")
	name := fs.String("name", "", "node name")
	host := fs.String("host", "", "optional node host")
	if err := fs.Parse(args); err != nil {
		return enrollOptions{}, 2
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "agent enroll: unexpected arguments:", fs.Args())
		return enrollOptions{}, 2
	}
	if *tokenStdin {
		if *token != "" {
			_, _ = fmt.Fprintln(stderr, "agent enroll: use either --token or --token-stdin")
			return enrollOptions{}, 2
		}
		var err error
		if *token, err = readEnrollmentToken(stdin); err != nil {
			_, _ = fmt.Fprintln(stderr, "agent enroll: could not read enrollment token from standard input")
			return enrollOptions{}, 2
		}
	}
	baseURL, err := url.Parse(*center)
	if err != nil || (baseURL.Scheme != "http" && baseURL.Scheme != "https") || baseURL.Host == "" {
		_, _ = fmt.Fprintln(stderr, "agent enroll: --center must be an absolute http or https URL")
		return enrollOptions{}, 2
	}
	return enrollOptions{center: baseURL, token: *token, name: *name, host: *host, repair: *repair}, 0
}

func runEnrollWithInput(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	opts, code := parseEnrollFlags(args, stdin, stderr)
	if code != 0 {
		return code
	}
	credentialPath := getenv("SPEEDTEST_AGENT_CREDENTIAL", enroll.DefaultCredentialPath)
	if opts.repair {
		valid, err := existingEnrollmentValid(ctx, opts.center, credentialPath)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "agent enroll: could not verify existing enrollment")
			return 1
		}
		if valid {
			_, _ = fmt.Fprintln(stdout, "agent: existing enrollment is valid")
			return 0
		}
	}
	client := enroll.Client{BaseURL: opts.center, HTTP: &http.Client{Timeout: 30 * time.Second}}
	result, err := client.Enroll(ctx, enroll.Request{Token: opts.token, Name: opts.name, Host: opts.host, Agent: agentid.Current(version)})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "agent enroll: %v\n", err)
		return 1
	}
	if err := enroll.StoreCredential(credentialPath, result.Credential); err != nil {
		_, _ = fmt.Fprintf(stderr, "agent enroll: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "agent: enrolled node %q (%s)\n", opts.name, result.NodeID)
	_, _ = fmt.Fprintf(stdout, "agent: credential stored at %s\n", credentialPath)
	return 0
}

func readEnrollmentToken(reader io.Reader) (string, error) {
	raw, err := io.ReadAll(io.LimitReader(reader, 4097))
	if err != nil || len(raw) == 0 || len(raw) > 4096 {
		return "", errors.New("invalid token input")
	}
	token := strings.TrimSuffix(string(raw), "\n")
	token = strings.TrimSuffix(token, "\r")
	if token == "" || strings.TrimSpace(token) != token || strings.ContainsAny(token, "\r\n\x00") {
		return "", errors.New("invalid token input")
	}
	return token, nil
}

func runAgent(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "agent run: unexpected arguments:", fs.Args())
		return 2
	}

	logger := slog.New(slog.NewJSONHandler(stdout, nil))
	if err := godotenv.Load(".env"); err != nil && !errors.Is(err, os.ErrNotExist) {
		logger.Error("invalid environment file")
		return 1
	}
	flush := startErrorTracking(logger)
	defer flush()
	defer errtrack.Recover(map[string]string{"component": "agent"})

	in, ok := loadAgentInputs(logger)
	if !ok {
		return 1
	}
	cfg, centerURL, credential, path := in.cfg, in.centerURL, in.credential, in.path

	loop, err := runloop.New(cfg, centerURL, credential, version, logger)
	if errors.Is(err, engine.ErrPublicLibreSpeedCatalog) {
		logger.Error("agent initialization failed", "error", err.Error())
		return 1
	}
	if err != nil {
		logger.Error("agent initialization failed")
		return 1
	}

	logger.Info("agent started",
		"version", version,
		"name", cfg.Name,
		"expected_download_mbps", cfg.ExpectedDownloadMbps,
		"expected_upload_mbps", cfg.ExpectedUploadMbps,
		"interval", cfg.Interval.String(),
		"network_path", path.Description(),
	)

	err = loop.Serve(ctx)
	closeErr := loop.Close()
	if err != nil || closeErr != nil {
		logger.Error("agent stopped after lifecycle failure; inspect spool and configuration")
		errtrack.CaptureError(errors.Join(err, closeErr), map[string]string{"stage": "lifecycle"})
		return 1
	}

	logger.Info("agent stopped", "name", cfg.Name)
	return 0
}

// agentInputs is everything `agent run` needs before it starts: configuration, credential, network path and center.
type agentInputs struct {
	cfg        agentconfig.Config
	credential string
	path       netpath.Path
	centerURL  *url.URL
}

// loadAgentInputs reads and validates the configuration, the credential, the network binding and the center URL.
// Every failure is logged without secrets and reported as false.
func loadAgentInputs(logger *slog.Logger) (agentInputs, bool) {
	configPath := getenv("SPEEDTEST_AGENT_CONFIG", agentconfig.DefaultPath)
	credentialPath := getenv("SPEEDTEST_AGENT_CREDENTIAL", enroll.DefaultCredentialPath)
	cfg, err := agentconfig.Load(configPath)
	if err != nil {
		logger.Error("invalid configuration", "config", configPath, "error", err.Error())
		return agentInputs{}, false
	}
	// LoadCredential also refuses to start when the file is world-readable. The value is a secret and is only
	// handed to the control client.
	credential, err := enroll.LoadCredential(credentialPath)
	if err != nil {
		logger.Error("invalid credential", "credential", credentialPath, "error", err.Error())
		return agentInputs{}, false
	}
	path, err := netpath.Resolve(netpath.Binding{Interface: cfg.NetworkInterface, SourceIP: cfg.SourceIP})
	if err != nil {
		logger.Error("invalid network path", "error", err.Error())
		return agentInputs{}, false
	}
	centerURL, ok := parseCenterURL(getenv("SPEEDTEST_AGENT_CENTER", ""))
	if !ok {
		logger.Error("invalid center URL", "error", "SPEEDTEST_AGENT_CENTER must be an absolute http or https URL without userinfo, query or fragment")
		return agentInputs{}, false
	}
	return agentInputs{cfg: cfg, credential: credential, path: path, centerURL: centerURL}, true
}

// parseCenterURL accepts only an absolute http or https URL without userinfo, query or fragment.
func parseCenterURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || raw == "" || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, false
	}
	return u, true
}

func runUninstall(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	fs.SetOutput(stderr)
	all := fs.Bool("all", false, "also stop and remove the service, the binary, the state directories and the agent account (run as root)")
	root := fs.String("root", "", "directory that holds the installation, for tests; empty means the real system")
	keepUser := fs.Bool("keep-user", false, "with --all, keep the speedtest-agent account")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *all {
		if fs.NArg() != 0 {
			_, _ = fmt.Fprintln(stderr, "agent uninstall: unexpected arguments:", fs.Args())
			return 2
		}
		if !removeEverything(*root, *root == "", stdout, stderr, *keepUser) {
			return 1
		}
		_, _ = fmt.Fprintln(stdout, "agent: uninstalled completely")
		return 0
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "agent uninstall: unexpected arguments:", fs.Args())
		return 2
	}

	configPath := getenv("SPEEDTEST_AGENT_CONFIG", agentconfig.DefaultPath)
	credentialPath := getenv("SPEEDTEST_AGENT_CREDENTIAL", enroll.DefaultCredentialPath)

	failed := false
	for _, p := range []string{credentialPath, configPath} {
		err := os.Remove(p)
		switch {
		case err == nil:
			_, _ = fmt.Fprintf(stdout, "agent: removed %s\n", p)
		case os.IsNotExist(err):
			// already gone; nothing to do
		default:
			_, _ = fmt.Fprintf(stderr, "agent uninstall: remove %s: %v\n", p, err)
			failed = true
		}
	}
	if failed {
		return 1
	}

	// Best-effort: drop the agent's own directory when it is now empty.
	removeDirIfEmpty(filepath.Dir(credentialPath))
	removeDirIfEmpty(filepath.Dir(configPath))

	_, _ = fmt.Fprintln(stdout, "agent: uninstalled")
	return 0
}

func removeDirIfEmpty(dir string) {
	if dir == "" || dir == "." || dir == string(filepath.Separator) {
		return
	}
	if filepath.Base(filepath.Clean(dir)) != "speedtest-agent" {
		return
	}
	_ = os.Remove(dir)
}

// getenv returns the non-empty value of key, or def when unset or empty.
func getenv(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

// existingEnrollmentValid never places credentials in diagnostics or URLs.
func existingEnrollmentValid(ctx context.Context, center *url.URL, path string) (bool, error) {
	credential, err := enroll.LoadCredential(path)
	if err != nil {
		return false, nil
	}
	endpoint := *center
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + "/api/agent/config"
	endpoint.RawQuery = ""
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return false, errors.New("invalid center address")
	}
	req.Header.Set("Authorization", "Bearer "+credential)
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(req)
	if err != nil {
		return false, errors.New("center connection failed")
	}
	defer func() { _ = response.Body.Close() }()
	switch response.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return false, nil
	default:
		return false, errors.New("center verification unavailable")
	}
}

// runValidateLocalCatalog checks an operator-approved LibreSpeed server list with the same parser the public
// agent uses at start-up. It is read-only, never prints catalog content and never touches the environment.
func runValidateLocalCatalog(args []string, stdout, stderr io.Writer) int {
	const name = "agent validate-librespeed-local-json"
	fs := flag.NewFlagSet("validate-librespeed-local-json", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("file", "", "absolute path of the LibreSpeed server list")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, name+": unexpected arguments:", fs.Args())
		return 2
	}
	if !filepath.IsAbs(*file) {
		_, _ = fmt.Fprintln(stderr, name+": --file must be an absolute path")
		return 2
	}
	if engine.ValidateLocalServers(*file) != nil {
		_, _ = fmt.Fprintln(stderr, name+": the LibreSpeed server list is missing, invalid or unsupported by this build")
		return 1
	}
	_, _ = fmt.Fprintln(stdout, "agent: LibreSpeed server list is valid")
	return 0
}
