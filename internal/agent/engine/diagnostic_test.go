package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

const diagHelperEnv = "ENGINE_DIAG_HELPER"

// TestDiagnosticHelperProcess is re-executed as a subprocess; it is a no-op otherwise.
func TestDiagnosticHelperProcess(t *testing.T) {
	switch os.Getenv(diagHelperEnv) {
	case "exit":
		os.Exit(3)
	case "block":
		time.Sleep(time.Minute)
		os.Exit(0)
	}
}

func helperExitError(t *testing.T, mode string, kill bool) error {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestDiagnosticHelperProcess$")
	cmd.Env = append(os.Environ(), diagHelperEnv+"="+mode)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	if kill {
		if err := cmd.Process.Kill(); err != nil {
			t.Fatalf("kill helper: %v", err)
		}
	}
	err := cmd.Wait()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("helper error = %v, want *exec.ExitError", err)
	}
	return err
}

func runFailure(class ErrorClass, cause error) error {
	_, err := failed(Result{}, class, cause)
	return err
}

func TestDiagnoseSuccess(t *testing.T) {
	want := Diagnostic{Stage: "complete", ExitFamily: "ok", CLIVersion: "unknown"}
	if got := Diagnose(t.Context(), Result{}, nil); got != want {
		t.Fatalf("Diagnose() = %+v, want %+v", got, want)
	}
}

func TestDiagnoseErrors(t *testing.T) {
	tests := []struct {
		name, stage, family string
		err                 error
	}{
		{"invalid options", "options", "invalid_options", runFailure(InvalidOptions, nil)},
		{"binary missing", "start", "binary_missing", runFailure(BinaryMissing, &exec.Error{Name: "speedtest", Err: exec.ErrNotFound})},
		{"invalid output", "parse", "invalid_output", runFailure(InvalidResult, nil)},
		{"timeout", "execution", "timeout", runFailure(Timeout, context.DeadlineExceeded)},
		{"canceled", "execution", "canceled", runFailure(Canceled, context.Canceled)},
		{"rate limited", "execution", "rate_limited", runFailure(RateLimited, errors.New("exit status 1"))},
		{"exec error not started", "start", "not_started", runFailure(Execution, &exec.Error{Name: "speedtest", Err: errors.New("denied")})},
		{"path error not started", "start", "not_started", runFailure(License, &fs.PathError{Op: "fork/exec", Path: "/opt/speedtest", Err: fs.ErrPermission})},
		{"execution without cause", "execution", "failed", runFailure(Execution, nil)},
		{"exit error without state", "execution", "failed", runFailure(NoRoute, &exec.ExitError{})},
		{"wrapped run error", "parse", "invalid_output", fmt.Errorf("coordinator: %w", runFailure(InvalidResult, nil))},
		{"unknown class", "unknown", "unknown", runFailure(ErrorClass("future"), nil)},
		{"untyped error", "unknown", "unknown", errors.New("open /opt/speedtest: no such file")},
		{"untyped wrapped not exist", "unknown", "unknown", fmt.Errorf("resolve: %w", os.ErrNotExist)},
		{"untyped deadline", "unknown", "unknown", context.DeadlineExceeded},
		{"typed nil run error", "unknown", "unknown", error((*RunError)(nil))},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			want := Diagnostic{Stage: tc.stage, ExitFamily: tc.family, CLIVersion: "unknown"}
			if got := Diagnose(t.Context(), Result{}, tc.err); got != want {
				t.Fatalf("Diagnose() = %+v, want %+v", got, want)
			}
		})
	}
}

func TestDiagnoseExitedProcess(t *testing.T) {
	err := runFailure(Execution, helperExitError(t, "exit", false))
	want := Diagnostic{Stage: "execution", ExitFamily: "exited", CLIVersion: "unknown"}
	if got := Diagnose(t.Context(), Result{}, err); got != want {
		t.Fatalf("Diagnose() = %+v, want %+v", got, want)
	}
}

func TestDiagnoseSignaledProcess(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "plan9" {
		t.Skip("killed processes are not reported as signaled on this platform")
	}
	err := runFailure(ServerUnavailable, helperExitError(t, "block", true))
	want := Diagnostic{Stage: "execution", ExitFamily: "signaled", CLIVersion: "unknown"}
	if got := Diagnose(t.Context(), Result{}, err); got != want {
		t.Fatalf("Diagnose() = %+v, want %+v", got, want)
	}
}

func TestDiagnoseCLIVersion(t *testing.T) {
	tests := []struct{ name, raw, want string }{
		{"camel case", `{"cliVersion":"1.58.1"}`, "1.58.1"},
		{"snake case", `{"cli_version":"2.1"}`, "2.1"},
		{"four octet-sized components", `{"cliVersion":"1.2.3.4"}`, "unknown"},
		{"fallback after invalid camel case", `{"cliVersion":"v1.2","cli_version":"1.2"}`, "1.2"},
		{"single component", `{"cliVersion":"1"}`, "unknown"},
		{"five components", `{"cliVersion":"1.2.3.4.5"}`, "unknown"},
		{"prefix", `{"cliVersion":"v1.2.3"}`, "unknown"},
		{"empty component", `{"cliVersion":"1..2"}`, "unknown"},
		{"trailing newline", `{"cliVersion":"1.2\n"}`, "unknown"},
		{"injection", `{"cliVersion":"1.2; rm -rf /"}`, "unknown"},
		{"oversized component", `{"cliVersion":"1.1234567"}`, "unknown"},
		{"oversized string", `{"cliVersion":"` + strings.Repeat("1.", 100) + `1"}`, "unknown"},
		{"non ascii digit", `{"cliVersion":"1.\u0662"}`, "unknown"},
		{"number value", `{"cliVersion":1.2}`, "unknown"},
		{"nested only", `{"result":{"cliVersion":"1.2"}}`, "unknown"},
		{"other key", `{"version":"1.2"}`, "unknown"},
		{"top-level array", `[{"cliVersion":"1.2"}]`, "unknown"},
		{"ipv4 literal", `{"cliVersion":"192.168.1.10"}`, "unknown"},
		{"ipv4 with leading zeros", `{"cli_version":"010.000.000.001"}`, "unknown"},
		{"fallback after ipv4 camel case", `{"cliVersion":"10.0.0.1","cli_version":"1.2.3"}`, "1.2.3"},
		{"four components beyond octet", `{"cliVersion":"1.2.3.1000"}`, "1.2.3.1000"},
		{"three octet-sized components", `{"cliVersion":"10.0.1"}`, "10.0.1"},
		{"escaped key", `{"cliV\u0065rsion":"1.2"}`, "1.2"},
		{"malformed", `{"cliVersion":"1.2"`, "unknown"},
		{"null", `null`, "unknown"},
		{"absent", ``, "unknown"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Diagnose(t.Context(), Result{Raw: json.RawMessage(tc.raw)}, nil).CLIVersion; got != tc.want {
				t.Fatalf("CLIVersion = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDiagnoseFailureKeepsVersion(t *testing.T) {
	r := Result{Raw: json.RawMessage(`{"cli_version":"1.2.3","error":"boom"}`)}
	want := Diagnostic{Stage: "execution", ExitFamily: "failed", CLIVersion: "1.2.3"}
	if got := Diagnose(t.Context(), r, runFailure(Execution, nil)); got != want {
		t.Fatalf("Diagnose() = %+v, want %+v", got, want)
	}
}

func TestDiagnoseNeverCopiesSensitiveData(t *testing.T) {
	const secret = "s3cr3t-token"
	raw := json.RawMessage(`{"cliVersion":"s3cr3t-token","error":"s3cr3t-token","isp":"s3cr3t-token"}`)
	r := Result{ISP: secret, ExternalIP: secret, ResultURL: secret, Error: secret, Raw: raw}
	errs := []error{
		errors.New(secret),
		fmt.Errorf("%s: %w", secret, runFailure(Execution, errors.New(secret))),
		runFailure(RateLimited, &exec.Error{Name: secret, Err: errors.New(secret)}),
		nil,
	}
	for _, err := range errs {
		d := Diagnose(t.Context(), r, err)
		for _, field := range []string{d.Stage, d.ExitFamily, d.CLIVersion} {
			if strings.Contains(field, secret) {
				t.Fatalf("Diagnose() = %+v leaks sensitive data", d)
			}
		}
	}
}
