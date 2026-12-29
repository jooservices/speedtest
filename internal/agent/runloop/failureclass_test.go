package runloop

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jooservices/speedtest/internal/agent/engine"
	"github.com/jooservices/speedtest/internal/agent/report"
	"github.com/jooservices/speedtest/internal/shared/failureclass"
)

func TestAC2AC4FailureClassAndPinnedRetry(t *testing.T) {
	for _, tc := range []struct {
		reason   engine.ErrorClass
		class    string
		retry    bool
		messages []string
	}{
		{engine.RateLimited, "rate_limited", false, []string{
			"too many requests", "rate limit", "rate_limited", "HTTP 429", "HTTP/2 429 from provider"}},
		{engine.License, "other", false, []string{
			"license", "licence", "gdpr", "license acceptance required", "licence required", "licence refused", "gdpr consent required"}},
		{engine.Timeout, "timeout", true, []string{
			"timed out", "timeout", "deadline exceeded", "context deadline exceeded", "speedtest: timeout"}},
		{engine.NoRoute, "no_network", true, []string{
			"no route", "network is unreachable", "network unreachable", "cannot resolve", "could not resolve",
			"no such host", "lookup host", "speedtest: no_route", "no_network", "public_ip_unavailable", "network path unavailable"}},
		{engine.ServerUnavailable, "server_unreachable", true, []string{
			"server unavailable", "server is unavailable", "no server is currently available", "unable to connect to server",
			"server is not responding", "server not responding", "specified server unavailable",
			"connection refused", "speedtest: server_unavailable", "server_unreachable", "server is unreachable"}},
		{engine.BinaryMissing, "engine_missing", false, []string{
			"speedtest: binary_missing", "binary_missing", "executable file not found", "not found in $path"}},
		{engine.Execution, "other", false, []string{"unexpected exit", "specified server", "invalid specified server id"}},
	} {
		for _, message := range tc.messages {
			t.Run(message, func(t *testing.T) {
				raw := []byte(fmt.Sprintf(`{"type":"error","message":%q}`, message))
				measurement, runErr := engine.ParseOokla(raw)
				var failure *engine.RunError
				if !errors.As(runErr, &failure) || failure.Class != tc.reason {
					t.Fatalf("engine returned %v, want %s", runErr, tc.reason)
				}
				if retryAutomaticServer(t.Context(), runErr, 42) != tc.retry || retryAutomaticServer(t.Context(), runErr, 0) {
					t.Fatalf("want pinned retry %t and no automatic-server retry", tc.retry)
				}
				row, err := report.FromEngine(measurement, report.Options{})
				if err != nil {
					t.Fatal(err)
				}
				if direct := failureclass.FromText(message); direct != tc.class || row.FailureClass != tc.class {
					t.Fatalf("raw %s, report %s, want %s", direct, row.FailureClass, tc.class)
				}
			})
		}
	}
}

// The pinned deadline used to become an execution error, preventing fallback.
func TestAC3DeadlineRetriesAndReportsFinalFailure(t *testing.T) {
	argsLog := filepath.Join(t.TempDir(), "args.log")
	script := "#!/bin/sh\n[ \"$*\" = --version ] && exit 1\necho \"$*\" >> " + shellQuote(argsLog) + `
case "$*" in
 *'--server-id 54321'*) echo 'context deadline exceeded' >&2;;
 *) echo 'HTTP 429' >&2;;
esac
exit 1
`
	runner, closeCenter := newOoklaFallbackRunner(t, writeFallbackEngine(t, script), time.Second)
	defer closeCenter()
	out, runErr := runWithServerFallbackForEngine(t.Context(), runner, 54321, time.Second, false)
	var failure *engine.RunError
	if !errors.As(runErr, &failure) || failure.Class != engine.RateLimited {
		t.Fatalf("final error = %v, want rate limit", runErr)
	}
	if got := strings.Count(readFallbackArgs(t, argsLog), "\n"); got != 2 {
		t.Fatalf("engine calls = %d, want 2", got)
	}
	row, err := report.FromEngine(out.Measurement, report.Options{IP: out.PublicIP})
	if err != nil || row.FailureClass != failureclass.RateLimited {
		t.Fatalf("final class = %s, err = %v", row.FailureClass, err)
	}
}
