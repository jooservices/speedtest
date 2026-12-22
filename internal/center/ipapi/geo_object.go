package ipapi

import (
	"encoding/json"
	"net"
	"strings"

	"github.com/jooservices/speedtest/internal/center/geo"
)

// storedGeo mirrors the JSON written to ip_addresses.geo by the geolocation package.
type storedGeo struct {
	City           string            `json:"city"`
	Region         string            `json:"region"`
	Country        string            `json:"country"`
	Latitude       float64           `json:"latitude"`
	Longitude      float64           `json:"longitude"`
	TimeZone       string            `json:"time_zone"`
	AccuracyRadius float64           `json:"accuracy_radius"`
	ASN            uint              `json:"asn"`
	Organisation   string            `json:"organisation"`
	QualityScore   int               `json:"quality_score"`
	FieldSources   map[string]string `json:"field_sources"`
}

// GeoObjectAt adds a live quality score and inferred field sources to a stored record.
// It returns nil for an address that has no stored location.
func GeoObjectAt(ip string, source string, raw []byte, ageDays int) map[string]any {
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return nil
	}
	g, ok := decodeStoredGeo(raw)
	if !ok {
		return nil
	}
	version := 6
	if parsed.To4() != nil {
		version = 4
	}
	if source == "" {
		source = "unknown"
	}
	return geoObjectFromStored(parsed.String(), version, source, g, ageDays)
}

func decodeStoredGeo(raw []byte) (storedGeo, bool) {
	var g storedGeo
	if len(raw) == 0 || json.Unmarshal(raw, &g) != nil || storedGeoBlank(g) {
		return storedGeo{}, false
	}
	return g, true
}

func storedGeoBlank(g storedGeo) bool {
	return g.City == "" && g.Country == "" && g.ASN == 0 && g.Latitude == 0 && g.Longitude == 0
}

func geoObjectFromStored(ip string, version int, source string, g storedGeo, ageDays int) map[string]any {
	obj := map[string]any{"ip": ip, "version": version, "source": source}
	location := storedAsLocation(g)
	applyQuality(obj, &g, location, source, ageDays)
	applyFieldSources(obj, &g, location, source)
	applyNetwork(obj, g)
	applyPlace(obj, g)
	return obj
}

func storedAsLocation(g storedGeo) geo.Location {
	return geo.Location{
		City: g.City, Region: g.Region, Country: g.Country, Latitude: g.Latitude, Longitude: g.Longitude,
		TimeZone: g.TimeZone, AccuracyRadius: uint16(max(0, min(int(g.AccuracyRadius), 65535))), ASN: g.ASN, Organisation: g.Organisation,
		FieldSources: sourceFields(g.FieldSources),
	}
}

func applyQuality(obj map[string]any, g *storedGeo, location geo.Location, source string, ageDays int) {
	if g.QualityScore == 0 || ageDays > 0 {
		g.QualityScore = geo.QualityScore(location, source, ageDays)
	}
	obj["qualityScore"] = g.QualityScore
}

func applyFieldSources(obj map[string]any, g *storedGeo, location geo.Location, source string) {
	if len(g.FieldSources) == 0 {
		merged, _ := geo.MergeLocations(location, source, geo.Location{}, "")
		g.FieldSources = fieldSourcesMap(merged.FieldSources)
	}
	if len(g.FieldSources) > 0 {
		obj["fieldSources"] = g.FieldSources
	}
}

func applyNetwork(obj map[string]any, g storedGeo) {
	if g.ASN > 0 {
		obj["asn"] = g.ASN
	}
	if g.Organisation != "" {
		obj["asnOrg"] = g.Organisation
		obj["isp"] = g.Organisation
	}
}

func applyPlace(obj map[string]any, g storedGeo) {
	applyCountry(obj, g.Country)
	if g.Region != "" {
		obj["region"] = g.Region
	}
	if g.City != "" {
		obj["city"] = g.City
	}
	applyCoordinates(obj, g.Latitude, g.Longitude)
	if g.TimeZone != "" {
		obj["timezone"] = g.TimeZone
	}
	if g.AccuracyRadius > 0 {
		obj["radiusKm"] = g.AccuracyRadius
	}
}

func applyCountry(obj map[string]any, country string) {
	if country == "" {
		return
	}
	obj["country"] = country
	if len(country) == 2 {
		obj["countryCode"] = strings.ToUpper(country)
	}
}

func applyCoordinates(obj map[string]any, latitude, longitude float64) {
	if latitude != 0 || longitude != 0 {
		obj["lat"], obj["lon"] = latitude, longitude
	}
}

func sourceFields(values map[string]string) geo.FieldSources {
	return geo.FieldSources{City: values["city"], Region: values["region"], Country: values["country"], TimeZone: values["time_zone"],
		Organisation: values["organisation"], Coordinates: values["coordinates"], ASN: values["asn"], AccuracyRadius: values["accuracy_radius"]}
}

func fieldSourcesMap(sources geo.FieldSources) map[string]string {
	values := map[string]string{"city": sources.City, "region": sources.Region, "country": sources.Country, "time_zone": sources.TimeZone,
		"organisation": sources.Organisation, "coordinates": sources.Coordinates, "asn": sources.ASN, "accuracy_radius": sources.AccuracyRadius}
	for key, value := range values {
		if value == "" {
			delete(values, key)
		}
	}
	return values
}
