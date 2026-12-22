package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

type httpOp string

const (
	opReadiness       httpOp = "readiness"
	opBootstrap       httpOp = "bootstrap"
	opLogin           httpOp = "login"
	opSettings        httpOp = "settings"
	opDeliveryEnqueue httpOp = "delivery_enqueue"
	opDeliveryStatus  httpOp = "delivery_status"
	opRequest         httpOp = "request"
)

type httpFailureCategory string

const (
	catDeadline     httpFailureCategory = "deadline"
	catCanceled     httpFailureCategory = "canceled"
	catRefused      httpFailureCategory = "connection_refused"
	catReset        httpFailureCategory = "connection_reset"
	catEOF          httpFailureCategory = "eof"
	catUnclassified httpFailureCategory = "unclassified"
)

// httpOperation maps a request to a fixed label. Only the exact session
// bootstrap endpoint is "bootstrap"; delivery endpoints never are.
func httpOperation(method, path string) httpOp {
	p, _, _ := strings.Cut(path, "?")
	switch {
	case method == http.MethodGet && p == "/api/auth/me":
		return opBootstrap
	case method == http.MethodPost && p == "/api/auth/login":
		return opLogin
	case p == "/api/settings":
		return opSettings
	case method == http.MethodPost && strings.HasPrefix(p, "/api/notifications/test/"):
		return opDeliveryEnqueue
	case strings.HasPrefix(p, "/api/notifications/"):
		return opDeliveryStatus
	}
	return opRequest
}

// classifyHTTPError uses only errors.Is/As on standard-library sentinels.
// Timeouts are checked before cancellation because http.Client.Timeout
// surfaces as a net.Error with Timeout()==true.
func classifyHTTPError(err error) httpFailureCategory {
	if err == nil {
		return catUnclassified
	}
	var ne net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded),
		errors.As(err, &ne) && ne.Timeout():
		return catDeadline
	case errors.Is(err, context.Canceled):
		return catCanceled
	case errors.Is(err, syscall.ECONNREFUSED):
		return catRefused
	case errors.Is(err, syscall.ECONNRESET):
		return catReset
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return catEOF
	}
	return catUnclassified
}

func safeOp(op httpOp) httpOp {
	switch op {
	case opReadiness, opBootstrap, opLogin, opSettings, opDeliveryEnqueue, opDeliveryStatus:
		return op
	}
	return opRequest
}

// formatHTTPFailure never includes err.Error(), the URL, headers or body;
// *url.Error text embeds the full request URL.
func formatHTTPFailure(op httpOp, elapsed time.Duration, err error) string {
	return fmt.Sprintf("http failure op=%s elapsed_ms=%d category=%s",
		safeOp(op), elapsed.Milliseconds(), classifyHTTPError(err))
}

// doHTTP sends once (no retry) and fails the test via Fatal on transport error.
func doHTTP(tb testing.TB, client *http.Client, req *http.Request, op httpOp) *http.Response {
	tb.Helper()
	resp, _ := doHTTPTimed(tb, client, req, op)
	return resp
}

// doHTTPTimed is doHTTP that also returns the start time captured before the
// request, so body read/decode failures report total elapsed time.
func doHTTPTimed(tb testing.TB, client *http.Client, req *http.Request, op httpOp) (*http.Response, time.Time) {
	tb.Helper()
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		tb.Fatal(formatHTTPFailure(op, time.Since(start), err))
	}
	return resp, start
}

// decodeHTTPBody runs decode (body read + JSON decode) and on failure reports
// the same allowlisted diagnostic as doHTTP; never the raw error or body.
func decodeHTTPBody(tb testing.TB, op httpOp, start time.Time, decode func() error) {
	tb.Helper()
	if err := decode(); err != nil {
		tb.Fatal(formatHTTPFailure(op, time.Since(start), err))
	}
}
