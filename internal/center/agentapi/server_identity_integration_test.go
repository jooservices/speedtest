//go:build integration

package agentapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestLibreSpeedResultResolvesExactEndpointWhenHostsMatchIntegration(t *testing.T) {
	pool, ctx := openAgentAPIIntegrationDB(t)
	const node = "00000000-0000-4000-8000-000000000076"
	if _, err := pool.Exec(ctx, `INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps) VALUES($1,'Endpoint identity',100,50)`, node); err != nil {
		t.Fatal("could not create result node")
	}
	servers, err := json.Marshal([]ServerOption{
		{ID: 51, Name: "First path", Host: "shared.example.test", Endpoint: "https://shared.example.test/a"},
		{ID: 52, Name: "Second path", Host: "shared.example.test", Endpoint: "https://shared.example.test/b"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO node_engine_servers(node_id,engine,servers,pinned_server_id) VALUES($1,'librespeed',$2::jsonb,51)`, node, servers); err != nil {
		t.Fatal("could not create shared-host catalog")
	}
	result, err := ParseResult(libreSpeedResultWithEndpoint("00000000-0000-4000-8000-000000000077", "https://shared.example.test/b", 51))
	if err != nil {
		t.Fatal("could not parse result endpoint", err)
	}
	if duplicate, err := (&Postgres{Pool: pool}).SaveResult(ctx, node, result); err != nil || duplicate {
		t.Fatalf("save result duplicate=%t err=%v", duplicate, err)
	}
	var actual *int64
	var endpoint string
	if err := pool.QueryRow(ctx, `SELECT server_id,server->>'endpoint' FROM results WHERE id=$1`, result.ID).Scan(&actual, &endpoint); err != nil || actual == nil || *actual != 52 || endpoint != "https://shared.example.test/b" {
		t.Fatalf("stored identity id=%v endpoint=%q err=%v", actual, endpoint, err)
	}
}

func libreSpeedResultWithEndpoint(id, endpoint string, pinned int64) []byte {
	return []byte(`{"engine":"librespeed","id":"` + id + `","ts":"2026-11-11T12:00:00Z","status":"ok","down":100,"up":50,"ping":3,"jitter":null,"dLat":null,"uLat":null,"loss":null,"serverId":null,"ip":"203.0.113.5","threads":4,"bytesDown":1000,"bytesUp":500,"duration":1,"error":null,"manual":false,"server":{"name":"Second path","city":"","sponsor":"","host":"shared.example.test","endpoint":"` + endpoint + `"},"serverSelectionKnown":true,"pinnedServerId":` + jsonNumber(pinned) + `}`)
}

func jsonNumber(value int64) string { return strconv.FormatInt(value, 10) }

func TestConfigPoolAcquisitionQueryFailureAndConditionalCacheIntegration(t *testing.T) {
	basePool, ctx := openAgentAPIIntegrationDB(t)
	cfg := basePool.Config().Copy()
	cfg.MaxConns = 1
	cfg.MinConns = 0
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("new pool from copied config: %v", err)
	}
	defer pool.Close()

	const node = "00000000-0000-4000-8000-000000000078"
	if _, err := pool.Exec(ctx, `INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps) VALUES($1,'Config acquisition',100,50)`, node); err != nil {
		t.Fatalf("could not create config node: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO engine_schedules(node_id,engine,interval_minutes,offset_minutes,enabled,revision) VALUES($1,'ookla',30,0,true,1) ON CONFLICT DO NOTHING`, node); err != nil {
		t.Fatalf("could not create primary engine schedule: %v", err)
	}

	assertAcquire := func(step string) {
		t.Helper()
		acquireCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		conn, err := pool.Acquire(acquireCtx)
		if err != nil {
			t.Fatalf("%s: pool leaked sole connection: %v", step, err)
		}
		conn.Release()
	}

	store := &Postgres{Pool: pool}

	// Hold the sole connection and cancel the request to force acquisition failure.
	lease, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire sole lease: %v", err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	_, err = store.Config(canceledCtx, node)
	var staged *StageError
	if !errors.As(err, &staged) || staged.Stage != StageConfigAcquire || !errors.Is(err, context.Canceled) {
		lease.Release()
		t.Fatalf("acquire failure: err=%v", err)
	}
	if status, noted := serveNoted(store, httptest.NewRequest(http.MethodGet, "/api/agent/config", nil).WithContext(canceledCtx)); status != http.StatusInternalServerError || noted != StageConfigAcquire+"/"+ReasonCanceled {
		lease.Release()
		t.Fatalf("acquire failure HTTP: status=%d noted=%q", status, noted)
	}
	lease.Release()
	assertAcquire("after acquisition failure")

	// Set search_path to pg_catalog on the sole connection, then release it to force a query error.
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire connection for search_path: %v", err)
	}
	if _, err := conn.Exec(ctx, `SET search_path TO pg_catalog`); err != nil {
		conn.Release()
		t.Fatalf("set search_path: %v", err)
	}
	conn.Release()

	_, err = store.Config(ctx, node)
	var pgErr *pgconn.PgError
	if !errors.As(err, &staged) || staged.Stage != StageConfigQuery || !errors.As(err, &pgErr) || pgErr.Code != "42P01" || !errors.Is(err, pgErr) {
		t.Fatalf("query failure: err=%v", err)
	}
	if status, noted := serveNoted(store, httptest.NewRequest(http.MethodGet, "/api/agent/config", nil).WithContext(ctx)); status != http.StatusInternalServerError || noted != StageConfigQuery+"/"+ReasonDependency {
		t.Fatalf("query failure HTTP: status=%d noted=%q", status, noted)
	}
	assertAcquire("after query failure")

	// Restore search_path on the same pool and verify 200 then matching If-None-Match 304.
	restoreConn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire connection to restore search_path: %v", err)
	}
	if _, err := restoreConn.Exec(ctx, `RESET search_path`); err != nil {
		restoreConn.Release()
		t.Fatalf("reset search_path: %v", err)
	}
	restoreConn.Release()
	assertAcquire("after search_path restore")

	handler := Handler{Store: store}
	firstW := httptest.NewRecorder()
	handler.ServeNode(firstW, httptest.NewRequest(http.MethodGet, "/api/agent/config", nil).WithContext(ctx), node, "")
	etag := firstW.Header().Get("ETag")
	if firstW.Code != http.StatusOK || etag == "" || firstW.Header().Get("Cache-Control") != "private, no-cache" {
		t.Fatalf("subsequent 200: status=%d etag=%q cache=%q body=%s", firstW.Code, etag, firstW.Header().Get("Cache-Control"), firstW.Body.String())
	}
	assertAcquire("after 200")

	secondReq := httptest.NewRequest(http.MethodGet, "/api/agent/config", nil).WithContext(ctx)
	secondReq.Header.Set("If-None-Match", etag)
	secondW := httptest.NewRecorder()
	handler.ServeNode(secondW, secondReq, node, "")
	if secondW.Code != http.StatusNotModified || secondW.Body.Len() != 0 || secondW.Header().Get("ETag") != etag {
		t.Fatalf("conditional 304: status=%d len=%d etag=%q", secondW.Code, secondW.Body.Len(), secondW.Header().Get("ETag"))
	}
	assertAcquire("after 304")
}
