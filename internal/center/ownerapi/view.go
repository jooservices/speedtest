// Package ownerapi implements the dashboard (session-protected) read and write
// operations on nodes and results, producing the JSON objects of docs/openapi.yaml.
package ownerapi

import (
	"encoding/json"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jooservices/speedtest/internal/center/ipapi"
)

// ResultColumns lists the columns scanned by ScanResult, qualified with the alias r.
const ResultColumns = `r.id::text, r.node_id::text, r.ts, r.status, r.down_mbps, r.up_mbps, r.ping_ms, r.jitter_ms,
	r.down_latency_ms, r.up_latency_ms, r.loss_percent, r.server_id, r.server, host(r.ip), r.threads, r.bytes_down,
	r.bytes_up, r.duration_seconds, r.error, r.manual, r.raw, r.loaded_down, r.loaded_up, r.engine_isp,
	r.engine_result_id, r.engine_result_url, host(r.engine_ip), r.warnings, r.engine, r.failure_class,
	r.server_selection_known, r.pinned_server_id_at_test, r.isp_id::text`

// ResultView is a result in the shape of the contract plus the IP used to attach its location.
type ResultView struct {
	Object map[string]any
	IP     string
}

// ScanResult reads one row selected with ResultColumns followed by the columns for extra. The geo member is nil
// until the caller attaches it.
func ScanResult(row pgx.Row, extra ...any) (ResultView, error) {
	var id, nodeID, status, engine, failureClass string
	var ts time.Time
	var down, up, ping, jitter, dLat, uLat, loss, duration *float64
	var bytesDown, bytesUp *int64
	var threads int32
	var server, raw, loadedDown, loadedUp, warnings []byte
	var ip, errText, engineISP, engineResultID, engineResultURL, engineIP, ispID *string
	var manual bool
	var sid *int32
	var selectionKnown bool
	var pinnedSID *int64
	dest := []any{&id, &nodeID, &ts, &status, &down, &up, &ping, &jitter, &dLat, &uLat, &loss, &sid, &server, &ip,
		&threads, &bytesDown, &bytesUp, &duration, &errText, &manual, &raw, &loadedDown, &loadedUp, &engineISP,
		&engineResultID, &engineResultURL, &engineIP, &warnings, &engine, &failureClass, &selectionKnown, &pinnedSID, &ispID}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return ResultView{}, err
	}
	serverValue := jsonOrNil(server)
	var serverIDValue any
	if sid != nil {
		serverIDValue = int64(*sid)
	} else {
		serverIDValue = hostedNestedServerID(serverValue)
	}
	obj := map[string]any{
		"engine": engine, "id": id, "nodeId": nodeID, "ts": ts.UTC().Format(time.RFC3339Nano), "status": status,
		"down": nullable(down), "up": nullable(up), "ping": nullable(ping), "jitter": nullable(jitter),
		"dLat": nullable(dLat), "uLat": nullable(uLat), "loss": nullable(loss), "serverId": serverIDValue,
		"ip": nullable(ip), "threads": int64(threads), "bytesDown": nullable(bytesDown), "bytesUp": nullable(bytesUp),
		"duration": nullable(duration), "error": nullable(errText), "failureClass": failureClass, "manual": manual,
		"raw": jsonObject(raw), "server": serverValue, "geo": nil,
		"loadedDown": jsonOrNil(loadedDown), "loadedUp": jsonOrNil(loadedUp),
		"engineISP": nullable(engineISP), "engineResultId": nullable(engineResultID),
		"engineResultUrl": nullable(engineResultURL), "engineIp": nullable(engineIP), "warnings": jsonArray(warnings), "pinnedServerId": nullable(pinnedSID),
		"serverSelectionKnown": selectionKnown, "ispId": nullable(ispID),
	}
	obj["bytesTotal"] = totalBytes(bytesDown, bytesUp)
	view := ResultView{Object: obj}
	if ip != nil {
		view.IP = *ip
	}
	return view, nil
}

// hostedNestedServerID returns the nested server.id as the scalar serverId for a hosted result (non-empty raw
// server.host, as base enrichment required) whose scalar column is NULL. Storage keeps the scalar NULL; only the read model changes.
func hostedNestedServerID(server any) any {
	object, ok := server.(map[string]any)
	if !ok {
		return nil
	}
	if host, _ := object["host"].(string); host == "" {
		return nil
	}
	id, ok := object["id"].(float64)
	if !ok || id < 1 || id > math.MaxInt32 || id != math.Trunc(id) {
		return nil
	}
	return int64(id)
}

func totalBytes(down, up *int64) any {
	if down == nil || up == nil {
		return nil
	}
	if *up > 0 && *down > int64(^uint64(0)>>1)-*up {
		return int64(^uint64(0) >> 1)
	}
	return *down + *up
}

func nullable[T any](value *T) any {
	if value == nil {
		return nil
	}
	return *value
}

func jsonOrNil(raw []byte) any {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	return v
}

func jsonObject(raw []byte) any {
	if v, ok := jsonOrNil(raw).(map[string]any); ok {
		return v
	}
	return map[string]any{}
}

func jsonArray(raw []byte) any {
	if v, ok := jsonOrNil(raw).([]any); ok {
		return v
	}
	return []any{}
}

// GeoObject converts a stored geolocation record into the contract Geo object.
// It returns nil for an address that has no stored location.
func GeoObject(ip string, source string, raw []byte) map[string]any {
	return ipapi.GeoObjectAt(ip, source, raw, 0)
}
