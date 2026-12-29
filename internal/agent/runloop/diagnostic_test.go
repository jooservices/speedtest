package runloop

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/jooservices/speedtest/internal/agent/engine"
	"github.com/jooservices/speedtest/internal/agent/netpath"
)

func diagnosticTestLoop(buf *bytes.Buffer) *Loop {
	return &Loop{logger: slog.New(slog.NewJSONHandler(buf, nil))}
}

func diagnosticLogLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("log line is not JSON: %v", err)
		}
		lines = append(lines, entry)
	}
	return lines
}

func sameDiagnostic(a, b engine.Diagnostic) bool {
	return a == b
}

func TestFinishMeasurementRunPathFailure(t *testing.T) {
	pathErr := fmt.Errorf("network path: %w", errors.New("eth9 198.51.100.7 missing"))
	typed := &netpath.PathError{Err: pathErr}
	out := netpath.RunResult{}
	diag, err := finishMeasurementRun(t.Context(), &out, typed)
	if err != error(typed) {
		t.Fatalf("error changed: %v", err)
	}
	if out.Measurement.Error != "speedtest: network path unavailable" {
		t.Fatalf("measurement error = %q", out.Measurement.Error)
	}
	if diag.Stage != diagStageNetworkPath || diag.ExitFamily != diagFamilyPathUnavailable || diag.CLIVersion != "unknown" {
		t.Fatalf("diagnostic = %+v", diag)
	}
}

func TestDiagnoseMeasurementRunPathWrapperOnly(t *testing.T) {
	cause := errors.New("resolve failed")
	got := diagnoseMeasurementRun(t.Context(), engine.Result{}, &netpath.PathError{Err: cause})
	if got.Stage != diagStageNetworkPath || got.ExitFamily != diagFamilyPathUnavailable || got.CLIVersion != "unknown" {
		t.Fatalf("wrapped path diagnostic = %+v", got)
	}
	unknown := engine.Diagnostic{Stage: "unknown", ExitFamily: "unknown", CLIVersion: "unknown"}
	cases := []struct {
		name string
		m    engine.Result
		err  error
	}{
		{"unwrapped prefix text", engine.Result{}, errors.New("network path: resolve failed")},
		{"untyped lookalike wrapper", engine.Result{}, fmt.Errorf("network path: %w", cause)},
		{"other wrapper", engine.Result{}, fmt.Errorf("dial: %w", cause)},
		{"plain untyped error", engine.Result{}, cause},
		{"mirrored measurement error", engine.Result{Error: "speedtest: execution"}, &netpath.PathError{Err: cause}},
	}
	for _, tc := range cases {
		if got := diagnoseMeasurementRun(t.Context(), tc.m, tc.err); !sameDiagnostic(got, unknown) {
			t.Fatalf("%s: diagnostic = %+v", tc.name, got)
		}
	}
}

func TestDiagnoseMeasurementRunWrappedRunErrorIsNotPath(t *testing.T) {
	err := error(&netpath.PathError{Err: &engine.RunError{Class: engine.Timeout}})
	got := diagnoseMeasurementRun(t.Context(), engine.Result{}, err)
	want := engine.Diagnostic{Stage: "execution", ExitFamily: "timeout", CLIVersion: "unknown"}
	if !sameDiagnostic(got, want) {
		t.Fatalf("diagnostic = %+v", got)
	}
}

func TestNetworkPathErrorPreservesTextAndChain(t *testing.T) {
	cause := errors.New("resolve failed")
	err := fmt.Errorf("outer: %w", &netpath.PathError{Err: cause})
	if err.Error() != "outer: "+fmt.Errorf("network path: %w", cause).Error() {
		t.Fatalf("text = %q", err.Error())
	}
	var pathErr *netpath.PathError
	if !errors.Is(err, cause) || !errors.As(err, &pathErr) || pathErr.Err != cause {
		t.Fatalf("error chain broken: %v", err)
	}
	if got := diagnoseMeasurementRun(t.Context(), engine.Result{}, err); got.Stage != diagStageNetworkPath || got.ExitFamily != diagFamilyPathUnavailable {
		t.Fatalf("diagnostic = %+v", got)
	}
}

func TestFinishMeasurementRunUntypedFailureKeepsLegacyError(t *testing.T) {
	runErr := errors.New("unclassified failure")
	out := netpath.RunResult{}
	diag, err := finishMeasurementRun(t.Context(), &out, runErr)
	if err != runErr {
		t.Fatalf("error changed: %v", err)
	}
	if out.Measurement.Error != "speedtest: network path unavailable" {
		t.Fatalf("measurement error = %q", out.Measurement.Error)
	}
	if diag.Stage != "unknown" || diag.ExitFamily != "unknown" || diag.CLIVersion != "unknown" {
		t.Fatalf("diagnostic = %+v", diag)
	}
}

func TestLogMeasurementDiagnosticCountsOnlyKnownRetries(t *testing.T) {
	diag := engine.Diagnostic{Stage: "complete", ExitFamily: "ok", CLIVersion: "unknown"}
	for _, first := range []engine.ErrorClass{engine.License, engine.ErrorClass("arbitrary failure text")} {
		var buf bytes.Buffer
		diagnosticTestLoop(&buf).logMeasurementDiagnostic(true, "ookla", "result-3", first, diag)
		lines := diagnosticLogLines(t, &buf)
		if len(lines) != 1 || lines[0]["retryCount"] != float64(0) {
			t.Fatalf("first=%q lines = %v", first, lines)
		}
		if _, ok := lines[0]["firstFailureClass"]; ok {
			t.Fatalf("first=%q unexpected firstFailureClass", first)
		}
		if strings.Contains(buf.String(), string(first)) {
			t.Fatalf("first=%q leaked into log", first)
		}
	}
	for _, first := range []engine.ErrorClass{engine.NoRoute, engine.ServerUnavailable} {
		var buf bytes.Buffer
		diagnosticTestLoop(&buf).logMeasurementDiagnostic(true, "ookla", "result-4", first, diag)
		lines := diagnosticLogLines(t, &buf)
		if len(lines) != 1 || lines[0]["retryCount"] != float64(1) || lines[0]["firstFailureClass"] != string(first) {
			t.Fatalf("first=%q lines = %v", first, lines)
		}
	}
}

func TestFinishMeasurementRunPublicIPUnavailable(t *testing.T) {
	out := netpath.RunResult{}
	want := engine.Diagnose(t.Context(), out.Measurement, nil)
	diag, err := finishMeasurementRun(t.Context(), &out, nil)
	if err == nil || err.Error() != "speedtest: public_ip_unavailable" {
		t.Fatalf("error = %v", err)
	}
	if out.Measurement.Error != "speedtest: public_ip_unavailable" {
		t.Fatalf("measurement error = %q", out.Measurement.Error)
	}
	if diag.Stage != diagStagePublicIP || diag.ExitFamily != diagFamilyPublicIPUnavailable || diag.CLIVersion != want.CLIVersion {
		t.Fatalf("diagnostic = %+v", diag)
	}
}

func TestFinishMeasurementRunSuccessUsesDiagnose(t *testing.T) {
	out := netpath.RunResult{PublicIP: "203.0.113.10"}
	want := engine.Diagnose(t.Context(), out.Measurement, nil)
	diag, err := finishMeasurementRun(t.Context(), &out, nil)
	if err != nil || out.Measurement.Error != "" {
		t.Fatalf("success changed: err=%v measurement=%q", err, out.Measurement.Error)
	}
	if !sameDiagnostic(diag, want) {
		t.Fatalf("diagnostic = %+v, want %+v", diag, want)
	}
}

func TestFinishMeasurementRunEngineFailureUsesDiagnose(t *testing.T) {
	runErr := &engine.RunError{Class: engine.ServerUnavailable}
	out := netpath.RunResult{Measurement: engine.Result{Error: runErr.Error()}, PublicIP: "203.0.113.10"}
	want := engine.Diagnose(t.Context(), out.Measurement, runErr)
	diag, err := finishMeasurementRun(t.Context(), &out, runErr)
	if err != error(runErr) || out.Measurement.Error != runErr.Error() {
		t.Fatalf("failure changed: err=%v measurement=%q", err, out.Measurement.Error)
	}
	if !sameDiagnostic(diag, want) {
		t.Fatalf("diagnostic = %+v, want %+v", diag, want)
	}
}

func TestFirstAttemptClassAndRetryCount(t *testing.T) {
	timeout := &engine.RunError{Class: engine.Timeout}
	cases := []struct {
		err   error
		class engine.ErrorClass
		count int
	}{
		{nil, "", 0},
		{errors.New("untyped"), "", 0},
		{timeout, engine.Timeout, 1},
		{fmt.Errorf("wrapped: %w", &engine.RunError{Class: engine.NoRoute}), engine.NoRoute, 1},
	}
	for _, tc := range cases {
		class := firstAttemptClass(tc.err)
		if class != tc.class || automaticRetryCount(class) != tc.count {
			t.Fatalf("err %v: class=%q count=%d", tc.err, class, automaticRetryCount(class))
		}
	}
}

func TestLogMeasurementDiagnosticSkipsSuppressedAndOtherProviders(t *testing.T) {
	diag := engine.Diagnostic{Stage: "run", ExitFamily: "rate_limited"}
	cases := []struct {
		spooled bool
		engine  string
	}{
		{false, "ookla"},
		{true, "librespeed"},
		{true, ""},
	}
	for _, tc := range cases {
		var buf bytes.Buffer
		diagnosticTestLoop(&buf).logMeasurementDiagnostic(tc.spooled, tc.engine, "result-1", "", diag)
		if buf.Len() != 0 {
			t.Fatalf("spooled=%v engine=%q logged %q", tc.spooled, tc.engine, buf.String())
		}
	}
}

func TestLogMeasurementDiagnosticSuccessOnceWithoutRetry(t *testing.T) {
	var buf bytes.Buffer
	diag := engine.Diagnostic{Stage: "complete", ExitFamily: "success", CLIVersion: "1.2.0"}
	diagnosticTestLoop(&buf).logMeasurementDiagnostic(true, "ookla", "result-1", "", diag)
	lines := diagnosticLogLines(t, &buf)
	if len(lines) != 1 {
		t.Fatalf("got %d log lines", len(lines))
	}
	entry := lines[0]
	if entry["msg"] != diagMessage || entry["id"] != "result-1" || entry["stage"] != "complete" || entry["exitFamily"] != "success" || entry["cliVersion"] != "1.2.0" {
		t.Fatalf("entry = %v", entry)
	}
	if entry["retryCount"] != float64(0) {
		t.Fatalf("retryCount = %v", entry["retryCount"])
	}
	if _, ok := entry["firstFailureClass"]; ok {
		t.Fatalf("unexpected firstFailureClass: %v", entry)
	}
}

func TestLogMeasurementDiagnosticRetryKeepsFirstFailure(t *testing.T) {
	var buf bytes.Buffer
	diag := engine.Diagnostic{Stage: "complete", ExitFamily: "success"}
	diagnosticTestLoop(&buf).logMeasurementDiagnostic(true, "ookla", "result-2", engine.Timeout, diag)
	lines := diagnosticLogLines(t, &buf)
	if len(lines) != 1 {
		t.Fatalf("got %d log lines", len(lines))
	}
	if lines[0]["retryCount"] != float64(1) || lines[0]["firstFailureClass"] != "timeout" {
		t.Fatalf("entry = %v", lines[0])
	}
}

func TestLogMeasurementDiagnosticIsSafe(t *testing.T) {
	secrets := []string{"eth9", "198.51.100.7", "203.0.113.9", "https://", "example.invalid", "secret-token"}
	pathErr := fmt.Errorf("network path: %w", errors.New("eth9 198.51.100.7 secret-token"))
	runErr := &engine.RunError{Class: engine.Execution}
	failed := engine.Result{
		ExternalIP: "203.0.113.9",
		ResultURL:  "https://example.invalid/result/secret-token",
		Raw:        json.RawMessage(`{"error":"secret-token at https://example.invalid/198.51.100.7"}`),
		Error:      runErr.Error(),
	}
	attempts := []struct {
		out netpath.RunResult
		err error
	}{
		{netpath.RunResult{}, &netpath.PathError{Err: pathErr}},
		{netpath.RunResult{Measurement: failed, PublicIP: "198.51.100.7"}, runErr},
	}
	allowed := map[string]bool{"time": true, "level": true, "msg": true, "id": true, "stage": true, "exitFamily": true, "cliVersion": true, "retryCount": true, "firstFailureClass": true}
	for _, attempt := range attempts {
		var buf bytes.Buffer
		out := attempt.out
		out.RetryFrom = engine.ServerUnavailable
		diag, _ := finishMeasurementRun(t.Context(), &out, attempt.err)
		diagnosticTestLoop(&buf).logMeasurementDiagnostic(true, "ookla", "result-3", out.RetryFrom, diag)
		for _, secret := range secrets {
			if strings.Contains(buf.String(), secret) {
				t.Fatalf("log leaked %q: %s", secret, buf.String())
			}
		}
		lines := diagnosticLogLines(t, &buf)
		if len(lines) != 1 {
			t.Fatalf("got %d log lines", len(lines))
		}
		for key := range lines[0] {
			if !allowed[key] {
				t.Fatalf("unexpected log field %q", key)
			}
		}
	}
}

func TestLocalVersionProvenanceSurvivesDiagnosticCorrection(t *testing.T) {
	var buf bytes.Buffer
	input := engine.Diagnostic{Stage: "complete", ExitFamily: "ok", CLIVersion: "1.2.0.84", VersionFromExecutable: true}
	diag := publicIPUnavailableDiagnostic(input)
	diagnosticTestLoop(&buf).logMeasurementDiagnostic(true, "ookla", "result-1", "", diag)
	lines := diagnosticLogLines(t, &buf)
	if len(lines) != 1 {
		t.Fatalf("local executable version emitted %d lines, want one", len(lines))
	}
	if lines[0]["cliVersion"] != "1.2.0.84" || lines[0]["cliVersionSource"] != "local_executable" || lines[0]["stage"] != "public_ip" {
		t.Fatalf("corrected diagnostic dropped trusted local metadata: %v", lines[0])
	}
}
