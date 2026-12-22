package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// recordingTB captures failures without failing the parent; Fatal ends the goroutine like testing.T.
type recordingTB struct {
	testing.TB
	mu     sync.Mutex
	failed bool
	msgs   []string
}

func (r *recordingTB) Helper() {}
func (r *recordingTB) rec(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failed = true
	r.msgs = append(r.msgs, s)
}
func (r *recordingTB) Fatal(a ...any)            { r.rec(fmt.Sprint(a...)); runtime.Goexit() }
func (r *recordingTB) Fatalf(f string, a ...any) { r.rec(fmt.Sprintf(f, a...)); runtime.Goexit() }
func (r *recordingTB) FailNow()                  { r.rec("FailNow"); runtime.Goexit() }
func (r *recordingTB) Error(a ...any)            { r.rec(fmt.Sprint(a...)) }
func (r *recordingTB) Errorf(f string, a ...any) { r.rec(fmt.Sprintf(f, a...)) }
func (r *recordingTB) Fail()                     { r.rec("Fail") }
func (r *recordingTB) Log(a ...any) {
	r.mu.Lock()
	r.msgs = append(r.msgs, fmt.Sprint(a...))
	r.mu.Unlock()
}
func (r *recordingTB) Logf(f string, a ...any) { r.Log(fmt.Sprintf(f, a...)) }

func runReported(t *testing.T, fn func(tb testing.TB)) (*recordingTB, bool) {
	t.Helper()
	rec := &recordingTB{TB: t}
	completed := false
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn(rec)
		completed = true
	}()
	<-done
	return rec, completed
}

type markers struct{ url, user, hdr, cookie, errText string }

func newMarkers(t *testing.T) markers {
	id := fmt.Sprintf("%x", time.Now().UnixNano())
	m := func(k string) string { return "SYNTHMARK-" + k + "-" + id }
	return markers{m("url"), m("user"), m("hdr"), m("cookie"), m("err")}
}

func (m markers) all() []string { return []string{m.url, m.user, m.hdr, m.cookie, m.errText} }

func (m markers) request(t *testing.T, ctx context.Context) *http.Request {
	u := "http://u:" + m.user + "@example.invalid/" + m.url + "?token=" + m.url
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		t.Fatal("build request")
	}
	req.Header.Set("Authorization", "Bearer "+m.hdr)
	req.Header.Set("Cookie", "session="+m.cookie)
	return req
}

var diagLine = regexp.MustCompile(`^http failure op=([a-z_]+) elapsed_ms=(\d+) category=([a-z_]+)$`)

func assertReported(t *testing.T, rec *recordingTB, completed bool, m markers, op httpOp, cat httpFailureCategory, minMS int64) {
	t.Helper()
	if completed || !rec.failed {
		t.Fatal("failing request was reported as success")
	}
	if len(rec.msgs) != 1 {
		t.Fatalf("want exactly one diagnostic, got %d", len(rec.msgs))
	}
	msg := rec.msgs[0]
	g := diagLine.FindStringSubmatch(msg)
	if g == nil {
		t.Fatalf("unexpected diagnostic shape: %q", msg)
	}
	if g[1] != string(op) || g[3] != string(cat) {
		t.Fatalf("got op=%s category=%s, want op=%s category=%s", g[1], g[3], op, cat)
	}
	ms := elapsedMS(t, g[2])
	if ms < minMS {
		t.Fatalf("elapsed_ms=%d < %d", ms, minMS)
	}
	for _, s := range append(m.all(), "example.invalid", "http://", "Bearer", "session=", "Get ") {
		if strings.Contains(msg, s) {
			t.Fatal("diagnostic leaked request data") // deliberately not printing msg
		}
	}
}

// elapsedMS parses the regex-validated elapsed_ms digits, failing on overflow instead of yielding 0.
func elapsedMS(tb testing.TB, s string) int64 {
	tb.Helper()
	ms, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		tb.Fatalf("elapsed_ms %q is not a valid int64", s)
	}
	return ms
}

func TestHTTPDiagElapsedMSParse(t *testing.T) {
	var got int64
	rec, completed := runReported(t, func(tb testing.TB) { got = elapsedMS(tb, "42") })
	if !completed || rec.failed || got != 42 {
		t.Fatalf("valid elapsed_ms: completed=%v failed=%v got=%d", completed, rec.failed, got)
	}
	rec, completed = runReported(t, func(tb testing.TB) { elapsedMS(tb, "99999999999999999999") })
	if completed || !rec.failed {
		t.Fatal("overflowing elapsed_ms was not reported as a failure")
	}
}

func TestHTTPDiagBootstrapFailureCategoriesAC1(t *testing.T) {
	cases := []struct {
		name    string
		cat     httpFailureCategory
		timeout time.Duration
		minMS   int64
		ctx     func() context.Context
		rt      func(m markers) roundTripFunc
	}{
		{name: "deadline", cat: catDeadline, timeout: 50 * time.Millisecond, minMS: 50,
			rt: func(m markers) roundTripFunc {
				return func(r *http.Request) (*http.Response, error) {
					<-r.Context().Done()
					return nil, fmt.Errorf("%s: %w", m.errText, r.Context().Err())
				}
			}},
		{name: "canceled", cat: catCanceled,
			ctx: func() context.Context { c, cancel := context.WithCancel(context.Background()); cancel(); return c },
			rt: func(m markers) roundTripFunc {
				return func(r *http.Request) (*http.Response, error) {
					return nil, fmt.Errorf("%s: %w", m.errText, r.Context().Err())
				}
			}},
		{name: "refused", cat: catRefused, rt: func(m markers) roundTripFunc {
			return func(*http.Request) (*http.Response, error) {
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect "+m.errText, syscall.ECONNREFUSED)}
			}
		}},
		{name: "reset", cat: catReset, rt: func(m markers) roundTripFunc {
			return func(*http.Request) (*http.Response, error) {
				return nil, fmt.Errorf("%s: %w", m.errText, &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)})
			}
		}},
		{name: "eof", cat: catEOF, rt: func(m markers) roundTripFunc {
			return func(*http.Request) (*http.Response, error) { return nil, fmt.Errorf("%s: %w", m.errText, io.EOF) }
		}},
		{name: "unclassified", cat: catUnclassified, rt: func(m markers) roundTripFunc {
			return func(*http.Request) (*http.Response, error) { return nil, errors.New(m.errText) }
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newMarkers(t)
			ctx := context.Background()
			if tc.ctx != nil {
				ctx = tc.ctx()
			}
			client := &http.Client{Transport: tc.rt(m), Timeout: tc.timeout}
			req := m.request(t, ctx)
			rec, completed := runReported(t, func(tb testing.TB) {
				resp := doHTTP(tb, client, req, httpOperation(req.Method, "/api/auth/me"))
				_ = resp.Body.Close()
			})
			assertReported(t, rec, completed, m, opBootstrap, tc.cat, tc.minMS)
		})
	}
}

// AC1: wrapped syscall.ECONNREFUSED injected at the dial layer of a real
// http.Transport (no socket, no free-port race), classified via doHTTP.
func TestHTTPDiagTransportDialRefusedAC1(t *testing.T) {
	refusedNet, refusedAddr := func(n, a string) (string, string) { return n, a }("tcp", "127.0.0.1:0")
	refused := func(m markers) *net.OpError {
		return &net.OpError{Op: "dial", Net: refusedNet, Err: os.NewSyscallError("connect "+m.errText, syscall.ECONNREFUSED)}
	}
	cases := []struct {
		name string
		err  func(m markers) error
	}{
		{"op_error", func(m markers) error { return refused(m) }},
		{"fmt_wrapped", func(m markers) error { return fmt.Errorf("%s: %w", m.errText, refused(m)) }},
		{"double_wrapped", func(m markers) error {
			return fmt.Errorf("outer: %w", fmt.Errorf("%s: %w", m.errText, refused(m)))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newMarkers(t)
			req, err := http.NewRequest(http.MethodGet, "http://"+refusedAddr+"/"+m.url, nil)
			if err != nil {
				t.Fatal("build request")
			}
			req.Header.Set("Authorization", "Bearer "+m.hdr)
			var dials atomic.Int32
			tr := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
				dials.Add(1)
				return nil, tc.err(m)
			}}
			t.Cleanup(tr.CloseIdleConnections)
			client := &http.Client{Transport: tr, Timeout: 3 * time.Second}
			rec, completed := runReported(t, func(tb testing.TB) { doHTTP(tb, client, req, opBootstrap) })
			assertReported(t, rec, completed, m, opBootstrap, catRefused, 0)
			if n := dials.Load(); n != 1 {
				t.Fatalf("dials=%d, want 1", n)
			}
			if strings.Contains(rec.msgs[0], refusedAddr) {
				t.Fatal("diagnostic leaked address")
			}
		})
	}
}

func TestHTTPDiagDeliveryNotLabelledBootstrapAC2(t *testing.T) {
	for _, c := range []struct {
		method, path string
		want         httpOp
	}{
		{"GET", "/api/auth/me", opBootstrap},
		{"POST", "/api/auth/me", opRequest},
		{"GET", "/api/notifications/deliveries", opDeliveryStatus},
		{"GET", "/api/notifications/deliveries?event=x", opDeliveryStatus},
		{"GET", "/api/notifications/deliveries/abc", opDeliveryStatus},
		{"POST", "/api/notifications/test/webhook", opDeliveryEnqueue},
		{"GET", "/api/settings", opSettings},
		{"GET", "/elsewhere", opRequest},
	} {
		if got := httpOperation(c.method, c.path); got != c.want {
			t.Errorf("%s %s = %s, want %s", c.method, c.path, got, c.want)
		}
	}
	m := newMarkers(t)
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("%s: %w", m.errText, io.ErrUnexpectedEOF)
	})}
	req := m.request(t, context.Background())
	rec, completed := runReported(t, func(tb testing.TB) {
		doHTTP(tb, client, req, httpOperation("GET", "/api/notifications/deliveries/abc"))
	})
	assertReported(t, rec, completed, m, opDeliveryStatus, catEOF, 0)
	if strings.Contains(rec.msgs[0], "bootstrap") {
		t.Fatal("delivery labelled bootstrap")
	}
}

func TestHTTPDiagUnknownOpIsFixed(t *testing.T) {
	m := newMarkers(t)
	msg := formatHTTPFailure(httpOp(m.url), time.Millisecond, errors.New(m.errText))
	if msg != "http failure op=request elapsed_ms=1 category=unclassified" {
		t.Fatal("unknown op or error text not mapped to fixed values")
	}
}

func TestClassifyHTTPErrorWrapped(t *testing.T) {
	wrap := func(e error) error {
		return &url.Error{Op: "Get", URL: "http://x", Err: fmt.Errorf("outer: %w", fmt.Errorf("inner: %w", e))}
	}
	for want, e := range map[httpFailureCategory]error{
		catDeadline:     context.DeadlineExceeded,
		catCanceled:     context.Canceled,
		catRefused:      syscall.ECONNREFUSED,
		catReset:        syscall.ECONNRESET,
		catEOF:          io.EOF,
		catUnclassified: errors.New("other"),
	} {
		if got := classifyHTTPError(wrap(e)); got != want {
			t.Errorf("classify(%v) = %s, want %s", e, got, want)
		}
	}
	if classifyHTTPError(wrap(os.ErrDeadlineExceeded)) != catDeadline {
		t.Error("os deadline")
	}
}

// failingBody yields data, then err; records Close.
type failingBody struct {
	data   []byte
	err    error
	closed atomic.Bool
}

func (b *failingBody) Read(p []byte) (int, error) {
	if len(b.data) > 0 {
		n := copy(p, b.data)
		b.data = b.data[n:]
		return n, nil
	}
	return 0, b.err
}
func (b *failingBody) Close() error { b.closed.Store(true); return nil }

func TestHTTPDiagBodyDecodeFailures(t *testing.T) {
	const delay = 20 * time.Millisecond
	cases := []struct {
		name string
		cat  httpFailureCategory
		err  func(m markers) error
	}{
		{"partial_json_unexpected_eof", catEOF, func(markers) error { return io.EOF }},
		{"read_deadline", catDeadline, func(m markers) error {
			return &net.OpError{Op: "read", Net: "tcp", Err: fmt.Errorf("%s: %w", m.errText, os.ErrDeadlineExceeded)}
		}},
		{"reset", catReset, func(m markers) error {
			return fmt.Errorf("%s: %w", m.errText, &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newMarkers(t)
			body := &failingBody{data: []byte(`{"echo":"` + m.url + `","n":1`), err: tc.err(m)}
			var calls atomic.Int32
			client := &http.Client{Timeout: 3 * time.Second, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				time.Sleep(delay)
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Set-Cookie": {"session=" + m.cookie}}, Body: body, Request: r}, nil
			})}
			req := m.request(t, context.Background())
			op := httpOperation(http.MethodGet, "/api/notifications/deliveries/abc")
			rec, completed := runReported(t, func(tb testing.TB) {
				resp, start := doHTTPTimed(tb, client, req, op)
				defer func() { _ = resp.Body.Close() }()
				var v map[string]any
				decodeHTTPBody(tb, op, start, func() error { return json.NewDecoder(resp.Body).Decode(&v) })
			})
			assertReported(t, rec, completed, m, opDeliveryStatus, tc.cat, delay.Milliseconds())
			if n := calls.Load(); n != 1 {
				t.Fatalf("round trips=%d, want 1", n)
			}
			if !body.closed.Load() {
				t.Fatal("body not closed")
			}
		})
	}
}

func TestHTTPDiagBodyDecodeSuccess(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"ok":true}`)), Request: r}, nil
	})}
	req := newMarkers(t).request(t, context.Background())
	var v map[string]any
	rec, completed := runReported(t, func(tb testing.TB) {
		resp, start := doHTTPTimed(tb, client, req, opSettings)
		defer func() { _ = resp.Body.Close() }()
		decodeHTTPBody(tb, opSettings, start, func() error { return json.NewDecoder(resp.Body).Decode(&v) })
	})
	if !completed || rec.failed || v["ok"] != true {
		t.Fatalf("decode success: completed=%v failed=%v", completed, rec.failed)
	}
}
