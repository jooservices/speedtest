package ipapi

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jooservices/speedtest/internal/center/geo"
)

func TestAC3IPAPIJSONMatchesRecordedFixture(t *testing.T) {
	got, err := json.Marshal(ac3IPDocument(t))
	if err != nil {
		t.Fatal(err)
	}
	assertAC3Fixture(t, "ac3_ipapi.json", got)
}

func ac3IPDocument(t *testing.T) map[string]any {
	t.Helper()
	store := &Store{DB: ac3DB{}}
	history, _, err := store.History(context.Background(), "", 1, 25)
	if err != nil {
		t.Fatal(err)
	}
	addresses, _, err := store.Addresses(context.Background(), "", 1, 25)
	if err != nil {
		t.Fatal(err)
	}
	locations, err := store.Map(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	lookup, err := (&Store{DB: ac3DB{}, Resolver: ac3Resolver{}}).Lookup(context.Background(), "203.0.113.5")
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{"addresses": addresses, "history": history, "lookup": lookup, "map": locations}
}

type ac3Resolver struct{}

func (ac3Resolver) Lookup(context.Context, string) (geo.Location, error) {
	return geo.Location{
		City: "Hanoi", Region: "Hanoi", Country: "vn", Latitude: 21.0285, Longitude: 105.8542,
		TimeZone: "Asia/Ho_Chi_Minh", AccuracyRadius: 20, ASN: 7552, Organisation: "Viettel Group", AgeDays: 2,
	}, nil
}

type ac3DB struct{}

func (ac3DB) QueryRow(context.Context, string, ...any) pgx.Row { return ipapiTestRow{} }

func (ac3DB) Query(_ context.Context, query string, _ ...any) (pgx.Rows, error) {
	return &ipapiTestRows{values: ac3Values(query), next: true}, nil
}

func ac3Values(query string) []any {
	ts := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	location := []byte(`{"city":"Hanoi","region":"Hanoi","country":"vn","latitude":21.0285,"longitude":105.8542,"time_zone":"Asia/Ho_Chi_Minh","accuracy_radius":20,"asn":7552,"organisation":"Viettel Group"}`)
	source := "GeoLite2"
	ispID, asn, organisation, name := "isp-id", uint(7552), "Viettel Group", "Viettel"
	switch {
	case strings.Contains(query, "node_ip_history"):
		return []any{"history-id", "node-id", ts, "203.0.113.1", "203.0.113.5", &source, location, nil, &source, location, nil,
			&ispID, &asn, &organisation, &name, &ispID, &asn, &organisation, &name}
	case strings.Contains(query, "node_ip_addresses") && !strings.Contains(query, "DISTINCT ON"):
		down, up := 100.0, 50.0
		return []any{"node-id", "203.0.113.5", ts, ts, int64(2), &down, &up, &source, location, nil}
	default:
		return []any{"node-id", "203.0.113.5", &source, location, nil}
	}
}

func assertAC3Fixture(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("recorded fixture %s: %v", name, err)
	}
	if !bytes.Equal(bytes.TrimSpace(got), bytes.TrimSpace(want)) {
		t.Fatalf("fixture %s mismatch\n got %s\nwant %s", name, got, want)
	}
}
