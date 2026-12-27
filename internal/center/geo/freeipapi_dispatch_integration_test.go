//go:build integration

package geo

import (
	"context"
	"errors"
	"fmt"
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
	a, broker := freeIPAPIBudgetTestInstance(t, pool, freeIPAPISkewedClock(-freeIPAPIClockSkew), server.URL, 60, 0)
	b, _ := freeIPAPIBudgetTestInstance(t, pool, freeIPAPISkewedClock(freeIPAPIClockSkew), server.URL, 60, 0)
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
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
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

func TestFreeIPAPIRedirectCannotBypassSharedQuotaIntegration(t *testing.T) {
	pool, ctx := freeIPAPIBudgetPool(t)
	freeIPAPIAvoidDatabaseMidnight(t, ctx, pool)
	var arrivals atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrivals.Add(1)
		if r.URL.Path != "/redirected" {
			w.Header().Set("Location", "/redirected")
			w.WriteHeader(http.StatusFound)
			return
		}
		_, _ = fmt.Fprint(w, `{"ipAddress":"198.51.100.7","countryCode":"US"}`)
	}))
	t.Cleanup(server.Close)
	provider, broker := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, 60, 0)
	_, err := provider.Lookup(ctx, "198.51.100.7")
	if !errors.Is(err, ErrBudgetExhausted) {
		t.Fatalf("redirect attempt should be refused by the shared short window: %v", err)
	}
	if got := arrivals.Load(); got != 1 {
		t.Fatalf("HTTP arrivals=%d, want only the first redirected response", got)
	}
	usage, err := broker.Usage(ctx, "freeipapi")
	if err != nil || usage.RequestsToday != 1 {
		t.Fatalf("durable usage=%d, error=%v, want one outbound attempt", usage.RequestsToday, err)
	}
	breaker := provider.(*jsonProvider).core.breaker
	breaker.mu.Lock()
	defer breaker.mu.Unlock()
	if breaker.failures != 0 || !breaker.openUntil.IsZero() {
		t.Fatalf("quota refusal after redirect changed provider circuit: failures=%d openUntil=%v", breaker.failures, breaker.openUntil)
	}
}
