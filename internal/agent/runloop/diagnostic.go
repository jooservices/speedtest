package runloop

import (
	"context"
	"errors"

	"github.com/jooservices/speedtest/internal/agent/engine"
	"github.com/jooservices/speedtest/internal/agent/netpath"
)

// Fixed, bounded labels for the measurement diagnostic log.
const (
	diagEngine                    = "ookla"
	diagMessage                   = "measurement diagnostic"
	diagStageNetworkPath          = "network_path"
	diagStagePublicIP             = "public_ip"
	diagFamilyPathUnavailable     = "path_unavailable"
	diagFamilyPublicIPUnavailable = "public_ip_unavailable"
)

// finishMeasurementRun applies the existing result error normalization and
// returns the safe diagnostic describing the final attempt.
func finishMeasurementRun(ctx context.Context, out *netpath.RunResult, runErr error) (engine.Diagnostic, error) {
	diag := diagnoseMeasurementRun(ctx, out.Measurement, runErr)
	if runErr != nil && out.Measurement.Error == "" {
		out.Measurement.Error = "speedtest: network path unavailable"
	}
	if out.PublicIP == "" && out.Measurement.ExternalIP == "" && out.Measurement.Error == "" {
		out.Measurement.Error = "speedtest: public_ip_unavailable"
		return publicIPUnavailableDiagnostic(diag), errors.New(out.Measurement.Error)
	}
	return diag, runErr
}

// diagnoseMeasurementRun labels network path failures only when the error carries
// the typed netpath.PathError and no engine error was mirrored. Any other
// untyped failure keeps the unknown diagnostic from engine.Diagnose.
func diagnoseMeasurementRun(ctx context.Context, m engine.Result, err error) engine.Diagnostic {
	diag := engine.Diagnose(ctx, m, err)
	if m.Error == "" && isNetworkPathError(err) {
		diag.Stage, diag.ExitFamily = diagStageNetworkPath, diagFamilyPathUnavailable
	}
	return diag
}

// isNetworkPathError recognizes only the typed error Runner.Run returns on
// network path resolution failure. A wrapped engine RunError keeps its own class.
func isNetworkPathError(err error) bool {
	var pathErr *netpath.PathError
	if !errors.As(err, &pathErr) {
		return false
	}
	var runErr *engine.RunError
	return !errors.As(err, &runErr)
}

func publicIPUnavailableDiagnostic(diag engine.Diagnostic) engine.Diagnostic {
	diag.Stage, diag.ExitFamily = diagStagePublicIP, diagFamilyPublicIPUnavailable
	return diag
}

// firstAttemptClass returns the bounded engine class of a failed attempt.
func firstAttemptClass(err error) engine.ErrorClass {
	var runErr *engine.RunError
	if errors.As(err, &runErr) {
		return runErr.Class
	}
	return ""
}

// knownRetryClass reports whether a class is one that triggers the automatic fallback.
func knownRetryClass(c engine.ErrorClass) bool {
	switch c {
	case engine.ServerUnavailable, engine.NoRoute, engine.Timeout:
		return true
	}
	return false
}

// automaticRetryCount counts actual fallback measurements, never server list lookups.
func automaticRetryCount(first engine.ErrorClass) int {
	if !knownRetryClass(first) {
		return 0
	}
	return 1
}

func measurementDiagnosticAttrs(resultID string, first engine.ErrorClass, diag engine.Diagnostic) []any {
	retries := automaticRetryCount(first)
	attrs := []any{
		"id", resultID,
		"stage", diag.Stage,
		"exitFamily", diag.ExitFamily,
		"cliVersion", diag.CLIVersion,
		"retryCount", retries,
	}
	if diag.VersionFromExecutable {
		attrs = append(attrs, "cliVersionSource", "local_executable")
	}
	if retries > 0 {
		attrs = append(attrs, "firstFailureClass", string(first))
	}
	return attrs
}

// logMeasurementDiagnostic emits one safe log per durably spooled Ookla result.
// Results suppressed by the rate-limit gate are not spooled and are skipped.
func (l *Loop) logMeasurementDiagnostic(spooled bool, engineName, resultID string, first engine.ErrorClass, diag engine.Diagnostic) {
	if !spooled || engineName != diagEngine {
		return
	}
	l.logger.Info(diagMessage, measurementDiagnosticAttrs(resultID, first, diag)...)
}
