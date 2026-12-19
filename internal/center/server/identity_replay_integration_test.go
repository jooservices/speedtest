//go:build integration

package server

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/jooservices/speedtest/internal/center/agentapi"
	"github.com/jooservices/speedtest/internal/center/db/dbtest"
	"github.com/jooservices/speedtest/internal/center/nodes"
)

func TestAC1AC2AC3ResultIdentityReplayIntegration(t *testing.T) {
	pool, ctx, key := openServerIntegrationPool(t)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	service := nodes.NewService(pool, key)
	node, token := enrollIngestionNode(t, ctx, service, "ingestion-edge")
	_, otherToken := enrollIngestionNode(t, ctx, service, "other-edge")
	hook := &recordingHook{}
	store := &agentapi.Postgres{Pool: pool, Hook: hook}

	seq := 709 // first id is ...710

	// newFailed decodes a fresh ingestionResult and turns it into a failed result with a unique id.
	newFailed := func(t *testing.T, errText string) map[string]any {
		t.Helper()
		var m map[string]any
		if err := json.Unmarshal([]byte(ingestionResult), &m); err != nil {
			t.Fatalf("decode ingestionResult: %v", err)
		}
		seq++
		m["status"], m["down"], m["up"], m["ping"] = "failed", nil, nil, nil
		m["error"] = errText
		m["id"] = fmt.Sprintf("00000000-0000-4000-8000-%012d", seq)
		delete(m, "failureClass")
		return m
	}

	// body encodes the item and wraps it as {"results":[item]}.
	body := func(t *testing.T, item map[string]any) string {
		t.Helper()
		b, err := json.Marshal(item)
		if err != nil {
			t.Fatalf("encode item: %v", err)
		}
		return `{"results":[` + string(b) + `]}`
	}

	newPost := func() func(t *testing.T, tok, b string, want int) string {
		handler := NewHandler(Options{NodeCredentials: service, AgentAPI: store,
			Logger: slog.New(slog.NewJSONHandler(io.Discard, nil))})
		sent := map[string]int{}
		return func(t *testing.T, tok, b string, want int) string {
			t.Helper()
			// Requests are rate limited per node; staying within the burst keeps this subtest independent of timing.
			if sent[tok]++; sent[tok] > defaultAgentBurst {
				t.Fatalf("%d requests for one node on one handler exceed burst %d", sent[tok], defaultAgentBurst)
			}
			resp := ingestRequest(t, handler, tok, http.MethodPost, "/api/agent/results", b)
			outcomes(t, resp, want)
			return resp.Body.String()
		}
	}

	// stored asserts exactly one row carries the expected scalar and nested identity.
	stored := func(t *testing.T, item map[string]any, scalar, nested any) {
		t.Helper()
		var n int
		err := pool.QueryRow(ctx, "SELECT count(*) FROM results WHERE id=$1 AND node_id=$2 AND server_id IS NOT DISTINCT FROM $3::integer AND (server->>'id')::integer IS NOT DISTINCT FROM $4::integer",
			item["id"], node, scalar, nested).Scan(&n)
		if err != nil || n != 1 {
			t.Fatalf("stored identity %v/%v for %v: count=%d err=%v", scalar, nested, item["id"], n, err)
		}
	}

	// srv builds a valid server object, omitting the id key when id is 0.
	srv := func(id int) map[string]any {
		s := map[string]any{"host": "test.example", "name": "edge"}
		if id != 0 {
			s["id"] = id
		}
		return s
	}

	// catalog adds a catalog entry for test.example with the given id.
	catalog := func(t *testing.T, n int) {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO node_engine_servers(node_id,engine,servers,refreshed_at)
VALUES($1,'ookla',jsonb_build_array(jsonb_build_object('id',$2::integer,'name','edge','host','test.example')),clock_timestamp()) ON CONFLICT(node_id,engine) DO UPDATE
SET servers=EXCLUDED.servers,refreshed_at=EXCLUDED.refreshed_at`, node, n); err != nil {
			t.Fatalf("catalog(%d): %v", n, err)
		}
	}

	shapes := []struct {
		name           string
		server         any
		scalar, nested any
	}{
		{"absent", nil, nil, nil},
		{"nested", srv(1), nil, 1},
		{"both", srv(1), 1, 1},
	}
	errTexts := []string{"invalid specified server id", "specified server unavailable", "licence refused: timeout"}

	for _, sh := range shapes {
		for _, msg := range errTexts {
			t.Run("AC1AC2 "+sh.name+"/"+msg, func(t *testing.T) {
				post := newPost()
				item := newFailed(t, msg)
				item["server"], item["serverId"] = sh.server, sh.scalar
				original := body(t, item)
				before := hook.calls

				post(t, token, original, 201)
				post(t, token, original, 200)
				foreign := post(t, otherToken, original, 409)
				if strings.Contains(foreign, node) || strings.Contains(foreign, "test.example") {
					t.Fatalf("foreign response leaks node or host: %s", foreign)
				}

				item["error"] = msg + " (changed)"
				post(t, token, body(t, item), 409)

				item["error"], item["server"] = msg, srv(2)
				post(t, token, body(t, item), 409)

				if got := hook.calls - before; got != 1 {
					t.Fatalf("insert hook calls = %d, want 1", got)
				}
				stored(t, item, sh.scalar, sh.nested)
			})
		}
	}

	t.Run("AC3 catalog identity replay", func(t *testing.T) {
		post := newPost()
		hostOnly := func() map[string]any {
			it := newFailed(t, "timeout")
			it["failureClass"], it["engine"] = "timeout", "ookla"
			it["serverId"], it["server"] = nil, srv(0)
			return it
		}

		// Host-only result saved before any catalog entry stays null/null.
		first := hostOnly()
		b1 := body(t, first)
		post(t, token, b1, 201)
		catalog(t, 81)
		post(t, token, b1, 200)
		stored(t, first, nil, nil)

		// Fresh host-only result resolves against the catalog and stays 81/81.
		second := hostOnly()
		b2 := body(t, second)
		post(t, token, b2, 201)
		catalog(t, 82)
		post(t, token, b2, 200)
		stored(t, second, 81, 81)

		// Nested-only keeps its supplied id and a null scalar despite the catalog.
		third := hostOnly()
		third["server"] = srv(1)
		b3 := body(t, third)
		post(t, token, b3, 201)
		catalog(t, 83)
		post(t, token, b3, 200)
		stored(t, third, nil, 1)

		third["server"] = srv(2)
		post(t, token, body(t, third), 409)

		// Simulate a legacy row enriched with the same ID as the submitted server.
		legacy := hostOnly()
		legacy["server"] = srv(81)
		legacy["serverId"] = 81
		post(t, token, body(t, legacy), 201)

		// Replay of the nested-only original submission is accepted.
		legacy["serverId"] = nil
		post(t, token, body(t, legacy), 200)

		// A different nested ID is rejected and the stored row is unchanged.
		legacy["server"] = srv(82)
		post(t, token, body(t, legacy), 409)
		stored(t, legacy, 81, 81)
	})
}
