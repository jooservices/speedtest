package geo

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestSingleAttemptTransportUsesFreshHTTP1Connections(t *testing.T) {
	var connections atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Proto)
	}))
	server.EnableHTTP2 = true
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.StartTLS()
	t.Cleanup(server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	trust := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}

	reused := server.Client().Transport.(*http.Transport)
	single := newSingleAttemptTransport()
	single.TLSClientConfig = trust
	const attempts = 20
	for _, tc := range []struct {
		name, proto string
		transport   *http.Transport
		dials       int32
	}{{"reused", "HTTP/2.0", reused, 1}, {"single attempt", "HTTP/1.1", single, attempts}} {
		connections.Store(0)
		client := &http.Client{Transport: tc.transport}
		started := time.Now()
		for range attempts {
			response, err := client.Get(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if err != nil || string(body) != tc.proto {
				t.Fatalf("%s: protocol=%q error=%v, want %s", tc.name, body, err, tc.proto)
			}
		}
		t.Logf("%s: %d requests, %d connections, mean %v", tc.name, attempts, connections.Load(), time.Since(started)/attempts)
		if got := connections.Load(); got != tc.dials {
			t.Fatalf("%s: connections=%d, want %d", tc.name, got, tc.dials)
		}
		tc.transport.CloseIdleConnections()
	}
}

func TestOnlyBrokeredFreeIPAPIReplacesTheTransport(t *testing.T) {
	cfg := defaultProviderConfig()
	broker, err := NewBudgetBroker(cfg, newProviderBudgetStore())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		provider string
		brokered bool
		replaced bool
	}{{"freeipapi", true, true}, {"freeipapi", false, false}, {"geojs", true, false}, {"ipwho", true, false}} {
		cfg.Budget = nil
		if tc.brokered {
			cfg.Budget = broker
		}
		core, err := newProviderCore(tc.provider, "https://provider.invalid", 0, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got := core.client.Transport != nil; got != tc.replaced || core.client.CheckRedirect == nil {
			t.Fatalf("%s brokered=%v: transport replaced=%v", tc.provider, tc.brokered, got)
		}
		if timeout := core.client.Timeout; (timeout == 0) != tc.replaced {
			t.Fatalf("%s brokered=%v: client timeout=%v", tc.provider, tc.brokered, timeout)
		}
	}
}

func TestFreeIPAPIWithoutASharedLedgerSendsNothing(t *testing.T) {
	var arrivals atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { arrivals.Add(1) }))
	t.Cleanup(server.Close)
	cfg := defaultProviderConfig()
	broker, err := NewBudgetBroker(cfg, newProviderBudgetStore())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Budget = broker
	core, err := newProviderCore("freeipapi", server.URL, 0, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := core.get(context.Background(), server.URL, ""); !errors.Is(err, errQuotaStoreUnavailable) || arrivals.Load() != 0 {
		t.Fatalf("error=%v arrivals=%d", err, arrivals.Load())
	}
}
