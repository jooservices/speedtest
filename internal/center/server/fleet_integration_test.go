//go:build integration

package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jooservices/speedtest/internal/center/agentapi"
	"github.com/jooservices/speedtest/internal/center/auth"
	"github.com/jooservices/speedtest/internal/center/db"
	"github.com/jooservices/speedtest/internal/center/db/dbtest"
	"github.com/jooservices/speedtest/internal/center/nodes"
	"github.com/jooservices/speedtest/internal/center/ownerapi"
)

type fleetHTTP struct {
	h                          http.Handler
	pool                       *pgxpool.Pool
	node, token, session, csrf string
}

func newFleetHTTP(t *testing.T, upgrade bool) fleetHTTP {
	t.Helper()
	pool, ctx, key := openServerIntegrationPool(t)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	if upgrade {
		upgradeFleetDB(t, pool)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO users(id,email,password_hash) VALUES ('00000000-0000-4000-8000-000000000901','owner@example.test',$1)`, integrationPasswordHash(t)); err != nil {
		t.Fatal(err)
	}
	store, err := auth.NewPostgresStore(pool)
	if err != nil {
		t.Fatal(err)
	}
	service, err := auth.NewService(store, auth.Config{SessionTTL: time.Hour, LoginMaxAttempts: 5, LoginWindow: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	credentials := nodes.NewService(pool, key)
	owner := &ownerapi.Store{DB: pool}
	h := NewHandler(Options{Auth: service, NodeCredentials: credentials, OwnerSchedules: owner, OwnerResults: owner, AgentAPI: &agentapi.Postgres{Pool: pool}})
	session, csrf := loginIntegrationOwner(t, h)
	id, token := enrollIngestionNode(t, ctx, credentials, "fleet")
	return fleetHTTP{h, pool, id, token, session, csrf}
}

func (f fleetHTTP) owner(method, path, body, tag string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://center.test"+path, strings.NewReader(body))
	if method == http.MethodGet {
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: f.session})
	} else {
		ownerHTTPWrite(req, f.session, f.csrf)
		req.Header.Set("If-Match", tag)
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec
}

func (f fleetHTTP) reportEngines(t *testing.T, names string, want int) {
	t.Helper()
	w := ingestRequest(t, f.h, f.token, "POST", "/api/agent/heartbeat", `{"agent":"2.0","uptime":30,"lastTest":null,"engines":[`+names+`]}`)
	if w.Code != want {
		t.Fatalf("heartbeat %s = %d %s", names, w.Code, w.Body)
	}
}

// Upgrade a populated schema from before engine_schedules existed.
func upgradeFleetDB(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := t.Context()
	for {
		var version int
		if err := pool.QueryRow(ctx, `SELECT max(version_id) FROM goose_db_version WHERE is_applied`).Scan(&version); err != nil {
			t.Fatal(err)
		}
		if version == 9 {
			break
		}
		if version < 9 {
			t.Fatalf("unexpected schema version %d", version)
		}
		if err := db.Migrate(ctx, pool, "down"); err != nil {
			t.Fatal(err)
		}
	}
	_, err := pool.Exec(ctx, `INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps,server_id) VALUES ('00000000-0000-4000-8000-000000000081','legacy',300,100,42);
 INSERT INTO schedules(node_id,interval_minutes,offset_minutes,enabled,revision) SELECT id,45,7,false,4 FROM nodes;
 INSERT INTO results(id,node_id,ts,status,threads,error) SELECT '00000000-0000-4000-8000-000000000082',id,now(),'failed',4,'legacy failure' FROM nodes;`)
	if err != nil {
		t.Fatal(err)
	}
	dbtest.MigrateUp(t, pool)
	var preserved bool
	err = pool.QueryRow(ctx, `SELECT n.primary_engine='ookla' AND r.engine='ookla' AND r.error='legacy failure' AND e.engine='ookla'
 AND (e.interval_minutes,e.offset_minutes,e.enabled,e.revision)=(45,7,false,4) AND p.pinned_server_id=42
 FROM nodes n JOIN engine_schedules e ON e.node_id=n.id JOIN results r ON r.node_id=n.id
 JOIN node_engine_servers p ON p.node_id=n.id AND p.engine=e.engine WHERE n.name='legacy'`).Scan(&preserved)
	if err != nil || !preserved {
		t.Fatal("legacy data changed", err)
	}
}

func (f fleetHTTP) save(t *testing.T, tag, body string, want int) string {
	t.Helper()
	w := f.owner("PUT", "/api/schedules/"+f.node, body, tag)
	if w.Code != want {
		t.Fatalf("schedule %s got %d %s, want %d", body, w.Code, w.Body, want)
	}
	if want == 422 && !strings.Contains(w.Body.String(), "installed engine") {
		t.Fatal(w.Body)
	}
	if want != 200 {
		return tag
	}
	next := w.Header().Get("ETag")
	if next == "" || next == tag {
		t.Fatal("stale replacement tag", next)
	}
	return next
}

func (f fleetHTTP) verifyPrimary(t *testing.T, name string, interval int, pin string) {
	t.Helper()
	cfg := ingestRequest(t, f.h, f.token, "GET", "/api/agent/config", "")
	if cfg.Code != 200 || responseString(t, cfg.Body.Bytes(), "data", "engine") != name || !strings.Contains(cfg.Body.String(), `"server":`+pin) {
		t.Fatal(cfg.Body)
	}
	var matches bool
	err := f.pool.QueryRow(t.Context(), `SELECT n.primary_engine=$2 AND e.interval_minutes=$3 AND
 (s.interval_minutes,s.offset_minutes,s.enabled)=(e.interval_minutes,e.offset_minutes,e.enabled)
 FROM nodes n JOIN schedules s ON s.node_id=n.id JOIN engine_schedules e ON e.node_id=n.id AND e.engine=n.primary_engine WHERE n.id=$1`, f.node, name, interval).Scan(&matches)
	if err != nil || !matches {
		t.Fatal("legacy schedule mismatch", name, err)
	}
}

func (f fleetHTTP) result(t *testing.T, name string, num int, want int) {
	t.Helper()
	data := strings.Replace(ingestionResult, "2026-11-03T00:00:00Z", time.Now().UTC().Format(time.RFC3339), 1)
	data = strings.Replace(data, "000000000001", fmt.Sprintf("%012d", num), 1)
	data = strings.Replace(data, `"down":123.4`, `"engine":"`+name+`","down":0`, 1)
	outcomes(t, ingestRequest(t, f.h, f.token, "POST", "/api/agent/results", `{"results":[`+data+`]}`), want)
}

func (f fleetHTTP) history(t *testing.T, name string, want int) {
	t.Helper()
	w := f.owner("GET", "/api/results?nodes="+f.node+"&engine="+name, "", "")
	if w.Code != want {
		t.Fatalf("history %s = %d %s", name, w.Code, w.Body)
	}
	if want == 200 {
		for _, field := range []string{`"engine":"` + name + `"`, `"down":0`, `"loss":null`} {
			if !strings.Contains(w.Body.String(), field) {
				t.Fatalf("%s missing in %s", field, w.Body)
			}
		}
	}
}

func (f fleetHTTP) rejectUnsupported(t *testing.T, tag string) {
	t.Helper()
	for i, name := range []string{"speedtestcli", "cloudflare"} {
		f.reportEngines(t, `"`+name+`"`, 422)
		f.save(t, tag, `{"engines":[{"engine":"`+name+`","enabled":true}]}`, 422)
		f.result(t, name, i+3, 422)
		f.history(t, name, 422)
	}
}

const catalogServers = `[{"id":77,"name":"catalog"}]`

// seedUnpinnedCatalog stores a refreshed catalog row for the current primary
// with no pin. This matches a node whose pin is held only in legacy nodes.server_id.
func (f fleetHTTP) seedUnpinnedCatalog(t *testing.T) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(), `INSERT INTO node_engine_servers(node_id,engine,servers,pinned_server_id,refreshed_at)
 SELECT id,primary_engine,$2::jsonb,NULL,'2026-11-01T00:00Z' FROM nodes WHERE id=$1
 ON CONFLICT(node_id,engine) DO UPDATE SET servers=EXCLUDED.servers,pinned_server_id=NULL,refreshed_at=EXCLUDED.refreshed_at`, f.node, catalogServers); err != nil {
		t.Fatal(err)
	}
}

// verifyCatalog checks that the switch filled only the missing Ookla pin and kept the catalog identity.
func (f fleetHTTP) verifyCatalog(t *testing.T) {
	t.Helper()
	var preserved bool
	err := f.pool.QueryRow(t.Context(), `SELECT servers=$2::jsonb AND refreshed_at='2026-11-01T00:00Z' AND pinned_server_id=77
 FROM node_engine_servers WHERE node_id=$1 AND engine='ookla'`, f.node, catalogServers).Scan(&preserved)
	if err != nil || !preserved {
		t.Fatal("ookla catalog row changed", err)
	}
}

func TestAC1AC3FleetIntegration(t *testing.T) {
	for _, schema := range []string{"clean", "upgraded"} {
		t.Run(schema, func(t *testing.T) {
			f := newFleetHTTP(t, schema == "upgraded")
			if _, err := f.pool.Exec(t.Context(), `UPDATE nodes SET server_id=77 WHERE id=$1`, f.node); err != nil {
				t.Fatal(err)
			}
			f.seedUnpinnedCatalog(t)
			// Simulate a prior independent engine write one revision ahead of
			// the legacy row. A replacement must invalidate the previous ETag.
			if _, err := f.pool.Exec(t.Context(), `UPDATE engine_schedules SET revision=revision+1 WHERE node_id=$1`, f.node); err != nil {
				t.Fatal(err)
			}
			f.reportEngines(t, `"librespeed"`, 200)
			f.verifyPrimary(t, "ookla", 60, "77")
			tag := f.owner("GET", "/api/schedules/"+f.node, "", "").Header().Get("ETag")
			f.rejectUnsupported(t, tag)
			const ookla = `{"engines":[{"engine":"ookla","interval":30,"enabled":true}]}`
			const libre = `{"engines":[{"engine":"librespeed","interval":30,"offset":2,"enabled":true}]}`
			f.save(t, tag, ookla, 422)
			f.save(t, tag, `{"interval":60,"offset":0,"enabled":true}`, 422)
			next := f.save(t, tag, libre, 200)
			f.save(t, tag, libre, 412)
			f.verifyPrimary(t, "librespeed", 30, `"auto"`)
			f.verifyCatalog(t)
			f.result(t, "librespeed", 1, 201)
			next = f.save(t, next, `{"interval":45,"offset":5,"enabled":true}`, 200)
			f.reportEngines(t, `"ookla","librespeed"`, 200)
			next = f.save(t, next, `{"engines":[{"engine":"ookla","enabled":true},{"engine":"librespeed","interval":45,"enabled":true}]}`, 200)
			f.verifyPrimary(t, "librespeed", 45, `"auto"`)
			f.reportEngines(t, `"ookla"`, 200)
			f.save(t, next, ookla, 200)
			f.verifyPrimary(t, "ookla", 30, "77")
			f.verifyCatalog(t)
			f.result(t, "ookla", 2, 201)
			f.history(t, "librespeed", 200)
			f.history(t, "ookla", 200)
		})
	}
}
