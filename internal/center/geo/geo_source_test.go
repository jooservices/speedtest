package geo

import (
	"context"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"testing"
)

// The geo_test.go fixtures are generated outside this snapshot (.tmp/*.mmdb), so these tests build tiny synthetic
// MMDBs with the same field layout. database_type is written directly into metadata, which keeps every offset
// correct; no metadata pointers exist, so nothing needs re-basing when the type string changes length.

const (
	dbipCity  = "DBIP-City-Lite"
	dbipASN   = "DBIP-ASN-Lite (compat=GeoLite2-ASN)"
	stockCity = "GeoIP2-City"
	stockASN  = "GeoLite2-ASN"
	probeIP   = "81.2.69.160" // first bit 0: reaches the single synthetic record
)

func mmStr(s string) []byte {
	if len(s) >= 29 { // sizes 29..284 use one extra size byte
		return append([]byte{0x40 | 29, byte(len(s) - 29)}, s...)
	}
	return append([]byte{0x40 | byte(len(s))}, s...)
}

func mmUint(typ byte, v uint64) []byte { // typ 5=uint16 6=uint32; 9=uint64 uses the extended type byte
	var raw []byte
	for ; v > 0; v >>= 8 {
		raw = append([]byte{byte(v)}, raw...)
	}
	if typ == 9 {
		return append([]byte{byte(len(raw)), 2}, raw...)
	}
	return append([]byte{typ<<5 | byte(len(raw))}, raw...)
}

func mmDouble(f float64) []byte {
	return binary.BigEndian.AppendUint64([]byte{0x68}, math.Float64bits(f))
}

func mmMap(pairs ...[]byte) []byte { // key, value, key, value...
	out := []byte{0xE0 | byte(len(pairs)/2)}
	for _, p := range pairs {
		out = append(out, p...)
	}
	return out
}

func mmArray(items ...[]byte) []byte {
	out := []byte{byte(len(items)), 4}
	for _, item := range items {
		out = append(out, item...)
	}
	return out
}

// mmdb builds a one-node IPv4 tree: addresses whose first bit is 0 return record, the rest are not found.
func mmdb(databaseType string, record []byte) []byte {
	tree := []byte{0, 0, 17, 0, 0, 1} // left -> data offset 0 (node_count 1 + 16), right -> empty (node_count)
	meta := mmMap(
		mmStr("node_count"), mmUint(6, 1), mmStr("record_size"), mmUint(5, 24), mmStr("ip_version"), mmUint(5, 4),
		mmStr("binary_format_major_version"), mmUint(5, 2), mmStr("binary_format_minor_version"), mmUint(5, 0),
		mmStr("build_epoch"), mmUint(9, 1700000000), mmStr("database_type"), mmStr(databaseType),
		mmStr("languages"), mmArray(mmStr("en")), mmStr("description"), mmMap(mmStr("en"), mmStr("synthetic test database")))
	tree = append(tree, make([]byte, 16)...)
	tree = append(tree, record...)
	tree = append(tree, "\xAB\xCD\xEFMaxMind.com"...)
	return append(tree, meta...)
}

func cityDB(databaseType string, withRegion bool) []byte {
	pairs := [][]byte{
		mmStr("city"), mmMap(mmStr("names"), mmMap(mmStr("en"), mmStr("London"))),
		mmStr("country"), mmMap(mmStr("iso_code"), mmStr("GB")),
		mmStr("location"), mmMap(mmStr("latitude"), mmDouble(51.5142), mmStr("longitude"), mmDouble(-0.0931),
			mmStr("time_zone"), mmStr("Europe/London"), mmStr("accuracy_radius"), mmUint(5, 100)),
	}
	if withRegion {
		pairs = append(pairs, mmStr("subdivisions"), mmArray(mmMap(mmStr("names"), mmMap(mmStr("en"), mmStr("England")))))
	}
	return mmdb(databaseType, mmMap(pairs...))
}

func asnDB(databaseType string) []byte {
	return mmdb(databaseType, mmMap(mmStr("autonomous_system_number"), mmUint(6, 15169),
		mmStr("autonomous_system_organization"), mmStr("Google Inc.")))
}

// openDBs writes the databases (nil = absent) under provider-neutral names; a config path never decides the source.
func openDBs(t *testing.T, city, asn []byte) *Reader {
	t.Helper()
	dir := t.TempDir()
	cfg := Config{CityPath: filepath.Join(dir, "geolite2-city.mmdb"), ASNPath: filepath.Join(dir, "geolite2-asn.mmdb")}
	for data, path := range map[*[]byte]string{&city: cfg.CityPath, &asn: cfg.ASNPath} {
		if *data != nil {
			if err := os.WriteFile(path, *data, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	r, err := Open(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func lookupProbe(t *testing.T, r *Reader) Location {
	t.Helper()
	location, err := r.Lookup(context.Background(), probeIP)
	if err != nil {
		t.Fatal(err)
	}
	return location
}

func fieldSourcesFor(citySource, asnSource string) FieldSources {
	return FieldSources{City: citySource, Region: citySource, Country: citySource, TimeZone: citySource,
		Coordinates: citySource, AccuracyRadius: citySource, ASN: asnSource, Organisation: asnSource}
}

func wantSources(t *testing.T, got FieldSources, citySource, asnSource string) {
	t.Helper()
	want := fieldSourcesFor(citySource, asnSource)
	if got != want {
		t.Fatalf("field sources = %+v, want %+v", got, want)
	}
}

func TestFieldSourcesFollowDatabaseMetadataAC1(t *testing.T) {
	for _, c := range []struct{ name, cityType, asnType, citySource, asnSource string }{
		{"AC1 DBIP city and ASN", dbipCity, dbipASN, "db-ip", "db-ip"},
		{"AC1 stock city and ASN", stockCity, stockASN, GeoLiteSource, GeoLiteSource},
		{"AC1 DBIP city, stock ASN", dbipCity, stockASN, "db-ip", GeoLiteSource},
		{"AC1 stock city, DBIP ASN", stockCity, dbipASN, GeoLiteSource, "db-ip"},
	} {
		t.Run(c.name, func(t *testing.T) {
			location := lookupProbe(t, openDBs(t, cityDB(c.cityType, true), asnDB(c.asnType)))
			if location.City != "London" || location.Region != "England" || location.ASN != 15169 || location.Organisation != "Google Inc." {
				t.Fatalf("values changed: %+v", location)
			}
			wantSources(t, location.FieldSources, c.citySource, c.asnSource)
		})
	}
}

func TestAbsentFieldsGetNoSourceAC3(t *testing.T) {
	t.Run("AC3 missing ASN database", func(t *testing.T) {
		location := lookupProbe(t, openDBs(t, cityDB(dbipCity, true), nil))
		if location.FieldSources.ASN != "" || location.FieldSources.Organisation != "" || location.FieldSources.City != "db-ip" {
			t.Fatalf("sources = %+v", location.FieldSources)
		}
	})
	t.Run("AC3 missing City database", func(t *testing.T) {
		location := lookupProbe(t, openDBs(t, nil, asnDB(dbipASN)))
		if location.FieldSources != (FieldSources{ASN: "db-ip", Organisation: "db-ip"}) {
			t.Fatalf("sources = %+v", location.FieldSources)
		}
	})
	t.Run("AC3 record without region", func(t *testing.T) {
		location := lookupProbe(t, openDBs(t, cityDB(dbipCity, false), asnDB(dbipASN)))
		if location.Region != "" || location.FieldSources.Region != "" || location.FieldSources.City != "db-ip" {
			t.Fatalf("region = %q sources = %+v", location.Region, location.FieldSources)
		}
	})
}

func TestReloadRecomputesOnlyReplacedEditionAC1(t *testing.T) {
	r := openDBs(t, cityDB(stockCity, true), asnDB(stockASN))
	reload := func(kind, target string, data []byte) {
		t.Helper()
		db, err := decode(data, kind)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.install(context.Background(), kind, target, data, db, "test"); err != nil {
			t.Fatal(err)
		}
	}
	reload("City", r.cfg.CityPath, cityDB(dbipCity, true))
	wantSources(t, lookupProbe(t, r).FieldSources, "db-ip", GeoLiteSource)
	reload("ASN", r.cfg.ASNPath, asnDB(dbipASN))
	wantSources(t, lookupProbe(t, r).FieldSources, "db-ip", "db-ip")
	reload("City", r.cfg.CityPath, cityDB(stockCity, true))
	wantSources(t, lookupProbe(t, r).FieldSources, GeoLiteSource, "db-ip")
}

type knownSources struct{ City, Country, ASN, Organisation, Coordinates string }

func assertValuesNotOverwritten(t *testing.T, merged Location) {
	t.Helper()
	if merged.City != "London" || merged.ASN != 15169 {
		t.Fatalf("lower-ranked source overwrote values: %+v", merged)
	}
}

func assertKnownSourcesKept(t *testing.T, merged Location) {
	t.Helper()
	fs := merged.FieldSources
	got := knownSources{fs.City, fs.Country, fs.ASN, fs.Organisation, fs.Coordinates}
	want := knownSources{"db-ip", "db-ip", "db-ip", "db-ip", "db-ip"}
	if got != want {
		t.Fatalf("known sources changed: %+v", merged.FieldSources)
	}
}

func assertGapFilled(t *testing.T, merged Location) {
	t.Helper()
	if merged.Region != "Ile-de-France" || merged.FieldSources.Region != "ipwho" {
		t.Fatalf("filled gap = %q from %q", merged.Region, merged.FieldSources.Region)
	}
}

func assertEmptyMergeKeepsSources(t *testing.T, known Location) {
	t.Helper()
	again, _ := MergeLocations(known, GeoLiteSource, Location{}, GeoLiteSource)
	if again.FieldSources != known.FieldSources {
		t.Fatalf("empty merge changed sources: %+v", again.FieldSources)
	}
}

func TestMergeKeepsKnownFieldSourcesAC3(t *testing.T) {
	known := lookupProbe(t, openDBs(t, cityDB(dbipCity, false), asnDB(dbipASN)))
	// The resolver passes GeoLiteSource as the fallback; it must not relabel fields that already have a source.
	merged, _ := MergeLocations(known, GeoLiteSource, Location{City: "Paris", Region: "Ile-de-France", Country: "FR", ASN: 1, Organisation: "Other"}, "ipwho")
	assertValuesNotOverwritten(t, merged)
	assertKnownSourcesKept(t, merged)
	assertGapFilled(t, merged)
	assertEmptyMergeKeepsSources(t, known)
}
