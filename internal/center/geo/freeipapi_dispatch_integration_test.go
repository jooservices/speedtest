//go:build integration

package geo

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type firstClientDispatchDelay struct {
	once  sync.Once
	inner http.RoundTripper
}

type recordingOutboundTransport struct {
	mu     sync.Mutex
	starts []time.Time
	inner  http.RoundTripper
}

func (t *recordingOutboundTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.mu.Lock()
	t.starts = append(t.starts, time.Now())
	t.mu.Unlock()
	return t.inner.RoundTrip(req)
}

func (t *recordingOutboundTransport) times() []time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]time.Time(nil), t.starts...)
}

func (t *firstClientDispatchDelay) RoundTrip(req *http.Request) (*http.Response, error) {
	t.once.Do(func() { time.Sleep(400 * time.Millisecond) })
	return t.inner.RoundTrip(req)
}

func TestFreeIPAPIDelayedClientDispatchPreservesShortWindowIntegration(t *testing.T) {
	pool, ctx := freeIPAPIBudgetPool(t)
	freeIPAPIAvoidDatabaseMidnight(t, ctx, pool)
	server, requests, arrivalTimes := freeIPAPIRecorder(t)
	// The longer fixture limit covers the database quota reservation under
	// concurrency and the paced sequence.
	longerRequest := func(cfg *ProviderConfig) { cfg.Timeout = 10 * time.Second }
	a, broker := freeIPAPIBudgetTestInstance(t, pool, freeIPAPISkewedClock(-freeIPAPIClockSkew), server.URL, 60, 0, longerRequest)
	b, _ := freeIPAPIBudgetTestInstance(t, pool, freeIPAPISkewedClock(freeIPAPIClockSkew), server.URL, 60, 0, longerRequest)
	core := a.(*jsonProvider).core
	starts := &recordingOutboundTransport{inner: http.DefaultTransport}
	for _, provider := range []Fallback{a, b} {
		client := provider.(*jsonProvider).core.client
		if dispatch, ok := client.Transport.(*freeIPAPIDispatchTransport); ok {
			dispatch.base = starts
		} else {
			// The pre-fix provider has no dispatch wrapper. Recording its send
			// start still exposes the compressed 11-in-10 counterexample.
			client.Transport = starts
		}
	}
	// Delay only the first request before the quota boundary. The original
	// provider-level reservation made 11 loopback arrivals fit in 9.814s.
	core.client.Transport = &firstClientDispatchDelay{inner: core.client.Transport}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	const spacing = 1010 * time.Millisecond
	admissions := make([]time.Time, 0, 11)
	var deadline time.Time
	for i := 0; i < 11; i++ {
		if i > 0 {
			freeIPAPISleepUntil(t, ctx, pool, deadline.Add(10*time.Millisecond))
		}
		provider := a
		if i%2 == 1 {
			provider = b
		}
		expectFreeIPAPILookup(t, ctx, provider, true)
		deadline = nextFreeIPAPIAdmission(t, ctx, pool)
		admissions = append(admissions, deadline.Add(-spacing))
	}
	arrivals := arrivalTimes()
	sends := starts.times()
	if len(arrivals) != 11 {
		t.Fatalf("arrivals=%d, want 11 measured loopback arrivals", len(arrivals))
	}
	if len(sends) != 11 {
		t.Fatalf("send starts=%d, want 11 measured outbound attempts", len(sends))
	}
	expectFreeIPAPICount(t, ctx, broker, requests, 11, 11)
	arrivalSpan := arrivals[10].Sub(arrivals[0])
	sendSpan := sends[10].Sub(sends[0])
	admissionSpan := admissions[10].Sub(admissions[0])
	t.Logf("11 durable admissions span %v; 11 send starts span %v; 11 loopback arrivals span %v; first arrival %s, last %s",
		admissionSpan, sendSpan, arrivalSpan, arrivals[0].Format(time.RFC3339Nano), arrivals[10].Format(time.RFC3339Nano))
	if admissionSpan < 10*time.Second || sendSpan < 10*time.Second || arrivalSpan < 10*time.Second {
		t.Fatalf("11 outbound attempts compressed into one 10-second window: arrivals=%v sends=%v admissions=%v", arrivalSpan, sendSpan, admissionSpan)
	}
}

// A delay inside the network transport happens after the quota admission.
func TestFreeIPAPIDelayInsideTransportPreservesShortWindowIntegration(t *testing.T) {
	pool, ctx := freeIPAPIBudgetPool(t)
	freeIPAPIAvoidDatabaseMidnight(t, ctx, pool)
	server, requests, arrivalTimes := freeIPAPIRecorder(t)
	a, broker := freeIPAPIBudgetTestInstance(t, pool, freeIPAPISkewedClock(-freeIPAPIClockSkew), server.URL, 60, 0)
	b, _ := freeIPAPIBudgetTestInstance(t, pool, freeIPAPISkewedClock(freeIPAPIClockSkew), server.URL, 60, 0)
	first := a.(*jsonProvider).core.client.Transport.(*freeIPAPIDispatchTransport)
	first.base = &firstClientDispatchDelay{inner: first.base}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for i := 0; i < 11; i++ {
		if i > 0 {
			freeIPAPISleepUntil(t, ctx, pool, nextFreeIPAPIAdmission(t, ctx, pool).Add(10*time.Millisecond))
		}
		provider := a
		if i%2 == 1 {
			provider = b
		}
		expectFreeIPAPILookup(t, ctx, provider, true)
	}
	expectFreeIPAPICount(t, ctx, broker, requests, 11, 11)
	arrivals := arrivalTimes()
	span := arrivals[10].Sub(arrivals[0])
	t.Logf("11 loopback arrivals span %v", span)
	if span < 10*time.Second {
		t.Fatalf("11 loopback arrivals span %v, want at least 10s", span)
	}
}

// Go silently replays a GET on a reused connection that closes without a response.
func TestFreeIPAPIClosedConnectionIsNotRetriedIntegration(t *testing.T) {
	pool, ctx := freeIPAPIBudgetPool(t)
	freeIPAPIAvoidDatabaseMidnight(t, ctx, pool)
	var arrivals, connections atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if arrivals.Add(1) == 2 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack second request: %v", err)
				return
			}
			_ = conn.Close()
			return
		}
		_, _ = fmt.Fprint(w, `{"ipAddress":"198.51.100.7","countryCode":"US"}`)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.Start()
	t.Cleanup(server.Close)
	provider, broker := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, 60, 0)
	started := time.Now()
	expectFreeIPAPILookup(t, ctx, provider, true)
	firstTook := time.Since(started)
	freeIPAPISleepUntil(t, ctx, pool, nextFreeIPAPIAdmission(t, ctx, pool).Add(10*time.Millisecond))
	started = time.Now()
	_, err := provider.Lookup(ctx, "198.51.100.7")
	usage, usageErr := broker.Usage(ctx, "freeipapi")
	t.Logf("lookups took %v and %v; second error=%v; reservations=%d arrivals=%d connections=%d",
		firstTook, time.Since(started), err, usage.RequestsToday, arrivals.Load(), connections.Load())
	if usageErr != nil || usage.RequestsToday != 2 || arrivals.Load() != 2 || err == nil {
		t.Fatalf("want 2 reservations, 2 arrivals and a failed second lookup: usage=%d arrivals=%d usageErr=%v err=%v",
			usage.RequestsToday, arrivals.Load(), usageErr, err)
	}
	if connections.Load() != 2 {
		t.Fatalf("connections=%d, want one fresh connection per attempt", connections.Load())
	}
}

func TestFreeIPAPIRedirectIsRejectedWithoutASecondLegIntegration(t *testing.T) {
	pool, ctx := freeIPAPIBudgetPool(t)
	freeIPAPIAvoidDatabaseMidnight(t, ctx, pool)
	var arrivals, followed atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrivals.Add(1)
		if r.URL.Path == "/redirected" {
			followed.Add(1)
		}
		w.Header().Set("Location", "/redirected")
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(server.Close)
	provider, broker := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, 60, 0)
	for call := int32(1); call <= 2; call++ {
		if call > 1 {
			freeIPAPISleepUntil(t, ctx, pool, nextFreeIPAPIAdmission(t, ctx, pool).Add(10*time.Millisecond))
		}
		_, err := provider.Lookup(ctx, "198.51.100.7")
		if err == nil || errors.Is(err, ErrBudgetExhausted) {
			t.Fatalf("redirected lookup %d = %v, want a provider error", call, err)
		}
		expectFreeIPAPICount(t, ctx, broker, &arrivals, int(call), call)
	}
	if followed.Load() != 0 {
		t.Fatalf("redirect legs sent=%d, want none", followed.Load())
	}
	if failures := provider.(*jsonProvider).core.breaker.failures; failures != 2 {
		t.Fatalf("breaker failures=%d, want each rejected redirect counted", failures)
	}

	var fallbacks atomic.Int32
	next := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fallbacks.Add(1)
		_, _ = fmt.Fprint(w, `{"ip":"198.51.100.7","success":true,"country_code":"US"}`)
	}))
	t.Cleanup(next.Close)
	cfg := defaultProviderConfig()
	second, err := newJSONProvider("ipwho", next.URL, 0, "", cfg, parseIPWho, ipwhoEndpoint)
	if err != nil {
		t.Fatal(err)
	}
	freeIPAPISleepUntil(t, ctx, pool, nextFreeIPAPIAdmission(t, ctx, pool).Add(10*time.Millisecond))
	location, err := NewResolver(nil, nil, provider, second).Lookup(ctx, "198.51.100.7")
	if err != nil || location.Country != "US" || arrivals.Load() != 3 || fallbacks.Load() != 1 {
		t.Fatalf("next fallback: country=%q error=%v freeipapi=%d ipwho=%d", location.Country, err, arrivals.Load(), fallbacks.Load())
	}
}
