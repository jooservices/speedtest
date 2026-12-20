package geo

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

func TestOfflineEditionsNilAndClosedAC2(t *testing.T) {
	var nilReader *Reader
	if got := nilReader.OfflineEditions(); len(got) != 0 {
		t.Fatalf("AC2 nil reader = %v", got)
	}
	r := openDBs(t, cityDB(dbipCity, true), asnDB(dbipASN))
	_ = r.Close()
	if got := r.OfflineEditions(); len(got) != 0 {
		t.Fatalf("AC2 closed reader = %v", got)
	}
}

func TestOfflineEditionsEmptyAndPartialAC2(t *testing.T) {
	if got := openDBs(t, cityDB(dbipCity, true), nil).OfflineEditions(); !reflect.DeepEqual(got, map[string]string{"city": "DBIP-City-Lite"}) {
		t.Fatalf("AC2 city only = %v", got)
	}
	if got := openDBs(t, nil, asnDB(dbipASN)).OfflineEditions(); !reflect.DeepEqual(got, map[string]string{"asn": "DBIP-ASN-Lite"}) {
		t.Fatalf("AC2 asn only = %v", got)
	}
}

func TestOfflineEditionsLoadedStripsCompatSuffixAC2(t *testing.T) {
	got := openDBs(t, cityDB(dbipCity, true), asnDB(dbipASN)).OfflineEditions()
	want := map[string]string{"city": "DBIP-City-Lite", "asn": "DBIP-ASN-Lite"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("AC2 loaded = %v, want %v", got, want)
	}
	for _, value := range got {
		if strings.Contains(value, "compat") || strings.ContainsAny(value, "/\\") {
			t.Fatalf("AC2 unsanitized edition %q", value)
		}
	}
}

func TestOfflineEditionsDropUnknownEditionAC2(t *testing.T) {
	for _, in := range []string{"Evil-City (compat=x)", "/etc/passwd", "", "DBIP-City-Lite-Extra"} {
		if name, ok := sanitizeEdition(in); ok {
			t.Errorf("AC2 accepted %q as %q", in, name)
		}
	}
}

func TestOfflineEditionsFollowReloadAC2(t *testing.T) {
	r := openDBs(t, cityDB(stockCity, true), asnDB(stockASN))
	if got := r.OfflineEditions(); got["city"] != "GeoIP2-City" || got["asn"] != "GeoLite2-ASN" {
		t.Fatalf("AC2 before reload = %v", got)
	}
	for _, c := range []struct {
		kind, target string
		data         []byte
	}{{"City", r.cfg.CityPath, cityDB(dbipCity, true)}, {"ASN", r.cfg.ASNPath, asnDB(dbipASN)}} {
		db, err := decode(c.data, c.kind)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.install(context.Background(), c.kind, c.target, c.data, db, "test"); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]string{"city": "DBIP-City-Lite", "asn": "DBIP-ASN-Lite"}
	if got := r.OfflineEditions(); !reflect.DeepEqual(got, want) {
		t.Fatalf("AC2 after reload = %v, want %v", got, want)
	}
}
