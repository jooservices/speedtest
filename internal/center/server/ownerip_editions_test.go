package server

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"testing"

	"github.com/jooservices/speedtest/internal/center/geo"
)

type fakeEditionsIP struct {
	fakeOwnerIP
	editions map[string]string
}

func (f *fakeEditionsIP) OfflineDatabases(context.Context) map[string]string { return f.editions }

type providersBody struct {
	Data []map[string]any `json:"data"`
	Meta map[string]any   `json:"meta"`
}

func getProviders(t *testing.T, store OwnerIPStore) (int, providersBody) {
	t.Helper()
	return getProvidersAt(t, store, "/api/ip/providers?include=offlineDatabases")
}

func getProvidersAt(t *testing.T, store OwnerIPStore, target string) (int, providersBody) {
	t.Helper()
	rec := do(ipHandlerFor(store), http.MethodGet, target, "", ownerRead)
	var body providersBody
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
	}
	return rec.Code, body
}

func TestProvidersMetaOfflineDatabasesAC2(t *testing.T) {
	providers := []geo.ProviderStatus{{}}
	for _, c := range []struct {
		name     string
		editions map[string]string
		want     map[string]any
	}{
		{"AC2 nil", nil, map[string]any{}},
		{"AC2 empty", map[string]string{}, map[string]any{}},
		{"AC2 city only", map[string]string{"city": "DBIP-City-Lite"}, map[string]any{"city": "DBIP-City-Lite"}},
		{"AC2 loaded", map[string]string{"city": "DBIP-City-Lite", "asn": "DBIP-ASN-Lite"}, map[string]any{"city": "DBIP-City-Lite", "asn": "DBIP-ASN-Lite"}},
		{"AC2 extra keys dropped", map[string]string{"asn": "DBIP-ASN-Lite", "path": "/secret", "city": ""}, map[string]any{"asn": "DBIP-ASN-Lite"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			code, body := getProviders(t, &fakeEditionsIP{fakeOwnerIP: fakeOwnerIP{providers: providers}, editions: c.editions})
			if code != http.StatusOK || len(body.Data) != 1 {
				t.Fatalf("AC2 status %d, data %v", code, body.Data)
			}
			if got := body.Meta["offlineDatabases"]; !reflect.DeepEqual(got, c.want) {
				t.Fatalf("AC2 meta.offlineDatabases = %v, want %v", got, c.want)
			}
		})
	}
}

func TestProvidersMetaReflectsReloadAC2(t *testing.T) {
	store := &fakeEditionsIP{fakeOwnerIP: fakeOwnerIP{providers: []geo.ProviderStatus{}}, editions: map[string]string{"city": "GeoLite2-City"}}
	if _, body := getProviders(t, store); body.Meta["offlineDatabases"].(map[string]any)["city"] != "GeoLite2-City" {
		t.Fatalf("AC2 before reload = %v", body.Meta)
	}
	store.editions = map[string]string{"city": "DBIP-City-Lite"}
	if _, body := getProviders(t, store); body.Meta["offlineDatabases"].(map[string]any)["city"] != "DBIP-City-Lite" {
		t.Fatalf("AC2 after reload = %v", body.Meta)
	}
}

func TestProvidersOlderStoreHasNoOfflineMetaAC2(t *testing.T) {
	code, body := getProviders(t, &fakeOwnerIP{providers: []geo.ProviderStatus{{}}})
	if _, present := body.Meta["offlineDatabases"]; code != http.StatusOK || present || len(body.Data) != 1 {
		t.Fatalf("AC2 older store: %d meta %v data %v", code, body.Meta, body.Data)
	}
}

func TestProvidersMetaRolesAC2(t *testing.T) {
	h := ipHandlerFor(&fakeEditionsIP{editions: map[string]string{"city": "DBIP-City-Lite"}})
	if rec := do(h, http.MethodGet, "/api/ip/providers", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("AC2 anonymous = %d", rec.Code)
	}
	if code, _ := getProviders(t, &fakeEditionsIP{}); code != http.StatusOK {
		t.Fatalf("AC2 owner read = %d", code)
	}
}

func TestProvidersDefaultOmitsOfflineDatabasesAC2(t *testing.T) {
	store := &fakeEditionsIP{fakeOwnerIP: fakeOwnerIP{providers: []geo.ProviderStatus{{}}}, editions: map[string]string{"city": "DBIP-City-Lite"}}
	for _, target := range []string{"/api/ip/providers", "/api/ip/providers?include=", "/api/ip/providers?include=other", "/api/ip/providers?include=x,offlineDatabases"} {
		code, body := getProvidersAt(t, store, target)
		if _, present := body.Meta["offlineDatabases"]; code != http.StatusOK || present || len(body.Data) != 1 || len(body.Meta) != 0 {
			t.Fatalf("AC2 %s: %d meta %v data %v", target, code, body.Meta, body.Data)
		}
	}
}
