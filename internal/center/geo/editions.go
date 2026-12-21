package geo

import (
	"strings"

	"github.com/oschwald/geoip2-golang"
)

// Keys of the map returned by OfflineEditions.
const (
	EditionCity = "city"
	EditionASN  = "asn"
)

// knownEditions is the closed list of database editions that may be reported. Anything else is dropped, so no
// metadata string from a database file can reach an API response.
var knownEditions = map[string]bool{
	"DBIP-City-Lite": true, "DBIP-ASN-Lite": true,
	"GeoLite2-City": true, "GeoLite2-ASN": true, "GeoIP2-City": true,
}

// sanitizeEdition strips the " (compat=...)" suffix and returns the edition only when it is on the closed list.
func sanitizeEdition(databaseType string) (string, bool) {
	name, _, _ := strings.Cut(databaseType, " (compat=")
	name = strings.TrimSpace(name)
	return name, knownEditions[name]
}

// editionOf reports the sanitized edition of an opened reader.
func editionOf(db *geoip2.Reader) (string, bool) {
	if db == nil {
		return "", false
	}
	return sanitizeEdition(db.Metadata().DatabaseType)
}

// OfflineEditions reports the editions of the currently opened City and ASN readers. A key is omitted when its
// reader is not open or its edition is not a known one. It is safe on a nil or closed Reader and never returns paths.
func (r *Reader) OfflineEditions() map[string]string {
	editions := map[string]string{}
	if r == nil {
		return editions
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if name, ok := editionOf(r.city); ok {
		editions[EditionCity] = name
	}
	if name, ok := editionOf(r.asn); ok {
		editions[EditionASN] = name
	}
	return editions
}
