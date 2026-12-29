package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os/exec"
	"strconv"
	"strings"
)

// Diagnostic is a log-safe summary of a Run outcome. It holds only fixed tokens
// and a validated CLI version. It never holds error text, output, arguments or result fields.
type Diagnostic struct {
	Stage, ExitFamily, CLIVersion string
	VersionFromExecutable         bool
}

const (
	diagUnknown      = "unknown"
	maxVersionDigits = 6
	maxVersionLen    = 4*maxVersionDigits + 3
)

// classDiagnoses maps classes whose stage and exit family follow from the class alone.
var classDiagnoses = map[ErrorClass][2]string{
	InvalidOptions: {"options", "invalid_options"},
	BinaryMissing:  {"start", "binary_missing"},
	InvalidResult:  {"parse", "invalid_output"},
	Timeout:        {"execution", "timeout"},
	Canceled:       {"execution", "canceled"},
	RateLimited:    {"execution", "rate_limited"},
}

// processClasses take their exit family from the subprocess error itself.
var processClasses = map[ErrorClass]bool{
	Execution:         true,
	NoRoute:           true,
	ServerUnavailable: true,
	License:           true,
}

// Diagnose summarizes a Run result and error. An error that is not a RunError
// (for example from upstream path resolution) stays unknown instead of being guessed.
func Diagnose(ctx context.Context, r Result, err error) Diagnostic {
	d := Diagnostic{Stage: diagUnknown, ExitFamily: diagUnknown, CLIVersion: cliVersion(r.Raw)}
	if d.CLIVersion == diagUnknown {
		if version := r.versionProbe.wait(ctx).verifiedValue(); version != "" {
			d.CLIVersion = version
			d.VersionFromExecutable = true
		}
	}
	if err == nil {
		d.Stage, d.ExitFamily = "complete", "ok"
		return d
	}
	var runErr *RunError
	if errors.As(err, &runErr) && runErr != nil {
		d.Stage, d.ExitFamily = runDiagnosis(runErr)
	}
	return d
}

func runDiagnosis(e *RunError) (stage, family string) {
	if pair, ok := classDiagnoses[e.Class]; ok {
		return pair[0], pair[1]
	}
	if processClasses[e.Class] {
		return processDiagnosis(e.cause)
	}
	return diagUnknown, diagUnknown
}

// processDiagnosis reports only what the error type proves. It never copies exit codes.
func processDiagnosis(cause error) (stage, family string) {
	var exitErr *exec.ExitError
	if errors.As(cause, &exitErr) && exitErr != nil && exitErr.ProcessState != nil {
		if exitErr.Exited() {
			return "execution", "exited"
		}
		return "execution", "signaled"
	}
	var execErr *exec.Error
	var pathErr *fs.PathError
	if errors.As(cause, &execErr) || errors.As(cause, &pathErr) {
		return "start", "not_started"
	}
	return "execution", "failed"
}

// mayHoldVersionKey cheaply rules out Raw that cannot contain a version key.
// Every accepted key contains "ersion"; any escape could spell one, so it decodes.
func mayHoldVersionKey(raw []byte) bool {
	return bytes.Contains(raw, []byte("ersion")) || bytes.IndexByte(raw, '\\') >= 0
}

// cliVersion accepts only an explicit top-level string version in a valid JSON object.
func cliVersion(raw json.RawMessage) string {
	if !mayHoldVersionKey(raw) {
		return diagUnknown
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return diagUnknown
	}
	for _, key := range []string{"cliVersion", "cli_version"} {
		var v string
		if json.Unmarshal(fields[key], &v) == nil && validVersion(v) {
			return v
		}
	}
	return diagUnknown
}

// validVersion is the raw-output gate: dotted numeric and never IPv4-shaped.
func validVersion(v string) bool {
	return validDotted(v) && !ipv4Like(strings.Split(v, "."))
}

// validDotted checks length and 2-4 numeric components only. Only trusted local
// provenance may rely on it alone; raw output must go through validVersion.
func validDotted(v string) bool {
	if len(v) > maxVersionLen {
		return false
	}
	parts := strings.Split(v, ".")
	if len(parts) < 2 || len(parts) > 4 {
		return false
	}
	for _, p := range parts {
		if !numericComponent(p) {
			return false
		}
	}
	return true
}

// ipv4Like reports a dotted quad of octet-sized numbers, which is ambiguous with
// an IPv4 address and therefore never reported as a CLI version.
func ipv4Like(parts []string) bool {
	if len(parts) != 4 {
		return false
	}
	for _, p := range parts {
		if n, err := strconv.Atoi(p); err != nil || n > 255 {
			return false
		}
	}
	return true
}

func numericComponent(p string) bool {
	if p == "" || len(p) > maxVersionDigits {
		return false
	}
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return false
		}
	}
	return true
}
