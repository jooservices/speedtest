//go:build integration

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jooservices/speedtest/internal/center/auth"
	"github.com/jooservices/speedtest/internal/center/db/dbtest"
	"github.com/jooservices/speedtest/internal/center/nodes"
	"github.com/jooservices/speedtest/internal/center/usage"
)

type ownerUsageCaller func(string, string, string, map[string]string, bool) *httptest.ResponseRecorder

type ownerUsageHTTPFixture struct {
	call ownerUsageCaller
	node string
	pool *pgxpool.Pool
	ctx  context.Context
}

func TestOwnerUsageHTTPFlowIntegration(t *testing.T) {
	fixture := setupOwnerUsageHTTP(t, nil)
	verifyUsageReads(t, fixture.call)
	etag := verifyBudgetWrites(t, fixture.call)
	verifyUsageAdvice(t, fixture.call, fixture.node)
	verifyBudgetDelete(t, fixture.call, etag)
	t.Log("PASS: authenticated usage/advice reads, validation, global budget create with ETag, stale-write rejection and deletion over HTTP/PostgreSQL")
}

func setupOwnerUsageHTTP(t *testing.T, now func() time.Time) ownerUsageHTTPFixture {
	t.Helper()
	pool, ctx, appKey := openServerIntegrationPool(t)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	password, err := auth.HashPassword("integration test owner password")
	if err != nil {
		t.Fatal("could not prepare integration owner")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO users(id,email,password_hash) VALUES('00000000-0000-4000-8000-000000000901','owner@example.test',$1)`, password); err != nil {
		t.Fatal(err)
	}
	authStore, err := auth.NewPostgresStore(pool)
	if err != nil {
		t.Fatal(err)
	}
	authService, err := auth.NewService(authStore, auth.Config{SessionTTL: time.Hour, LoginMaxAttempts: 5, LoginWindow: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	const node = "00000000-0000-4000-8000-000000000a81"
	if _, err := pool.Exec(ctx, `INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps) VALUES($1,'usage-node',100,50)`, node); err != nil {
		t.Fatal(err)
	}
	handler := NewHandler(Options{Auth: authService, NodeCredentials: nodes.NewService(pool, appKey), OwnerUsage: &usage.Store{DB: pool, Now: now}})
	session, csrf := loginIntegrationOwner(t, handler)
	call := func(method, path, body string, headers map[string]string, withSession bool) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, "http://center.test"+path, strings.NewReader(body))
		if withSession {
			if method == http.MethodGet {
				request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
			} else {
				ownerHTTPWrite(request, session, csrf)
			}
		}
		for key, value := range headers {
			request.Header.Set(key, value)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	return ownerUsageHTTPFixture{call: call, node: node, pool: pool, ctx: ctx}
}

const (
	usageFixtureISP = "22000000-0000-4000-8000-000000000220"
	usageOtherISP   = "22000000-0000-4000-8000-000000000223"
	usageGiB        = 1 << 30
)

func TestOwnerUsageSelectedWindowIntegration(t *testing.T) {
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	to := now.Add(-18 * time.Hour)
	fixture := setupOwnerUsageHTTP(t, func() time.Time { return now })
	seedOwnerUsageWindows(t, fixture, to)

	query := usage.Query{NodeID: fixture.node, Engine: "ookla", ISPID: usageFixtureISP, Group: "day", To: to}
	t.Run("AC1 selected API totals for all four windows", func(t *testing.T) {
		for _, tc := range []struct {
			window  time.Duration
			total   int64
			buckets int
		}{
			{6 * time.Hour, usageGiB, 1},
			{24 * time.Hour, usageGiB, 1},
			{7 * 24 * time.Hour, usageGiB, 1},
			{30 * 24 * time.Hour, 3 * usageGiB, 2},
		} {
			selected := query
			selected.From = to.Add(-tc.window)
			got := requestOwnerUsage(t, fixture.call, selected)
			if got.Totals.Total != tc.total || len(got.Series) != tc.buckets {
				t.Errorf("%s selected total/buckets = %d/%d; want %d/%d",
					tc.window, got.Totals.Total, len(got.Series), tc.total, tc.buckets)
			}
			assertOwnerUsageCalendar(t, got)
		}
	})
	t.Run("AC2 half-open UTC window and independent filters and calendar", func(t *testing.T) {
		query.From = to.Add(-6 * time.Hour)
		got := requestOwnerUsage(t, fixture.call, query)
		if len(got.Series) != 1 {
			t.Fatalf("six-hour UTC series = %+v; want one bucket", got.Series)
		}
		bucket := got.Series[0]
		if !bucket.Start.Equal(query.From) || bucket.Start.Location() != time.UTC || bucket.Total != usageGiB {
			t.Errorf("UTC bucket at inclusive start = %+v; want %s and %d bytes", bucket, query.From, usageGiB)
		}

		empty := query
		empty.From, empty.To = query.From.AddDate(0, 0, -1), query.To.AddDate(0, 0, -1)
		got = requestOwnerUsage(t, fixture.call, empty)
		if got.Totals.Total != 0 || len(got.Series) != 0 {
			t.Errorf("empty selected window returned %d bytes and %d buckets", got.Totals.Total, len(got.Series))
		}
		assertOwnerUsageCalendar(t, got)

		verifyOwnerUsageFilterIsolation(t, fixture.call, query)
	})
}

func seedOwnerUsageWindows(t *testing.T, fixture ownerUsageHTTPFixture, to time.Time) {
	t.Helper()
	pool, ctx := fixture.pool, fixture.ctx
	if _, err := pool.Exec(ctx, `INSERT INTO isps(id,asn,organisation,name)
        VALUES($1,64521,'Usage fixture network','Usage fixture ISP'),
              ($2,64522,'Alternate fixture network','Alternate fixture ISP')`, usageFixtureISP, usageOtherISP); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ip_addresses(ip) VALUES('203.0.113.11')`); err != nil {
		t.Fatal(err)
	}
	// Match the browser fixture's one and two GiB rows. The row exactly at
	// the selected end belongs to the current calendar month, but not the window.
	from := to.Add(-6 * time.Hour)
	older := to.Add(-169 * time.Hour)
	if _, err := pool.Exec(ctx, `INSERT INTO results(id,node_id,ts,status,engine,threads,bytes_down,bytes_up,duration_seconds,
        isp_id,down_mbps,up_mbps,ping_ms,server_id,server,ip)
        SELECT gen_random_uuid(),$1::uuid,fixture.ts,'ok',fixture.engine,4,fixture.bytes,0,1,fixture.isp,
               100,50,10,9,'{"id":9,"name":"JOOST-220 fixture"}'::jsonb,'203.0.113.11'::inet
          FROM (VALUES
                ($2::timestamptz,'ookla',$5::uuid,$7::bigint),
                ($3::timestamptz,'ookla',$5::uuid,2*$7::bigint),
                ($4::timestamptz,'ookla',$5::uuid,5*$7::bigint),
                ($2::timestamptz,'librespeed',$5::uuid,8*$7::bigint),
                ($2::timestamptz,'ookla',$6::uuid,16*$7::bigint)
          ) AS fixture(ts,engine,isp,bytes)`, fixture.node, from, older, to, usageFixtureISP, usageOtherISP, usageGiB); err != nil {
		t.Fatal(err)
	}
}

func requestOwnerUsage(t *testing.T, call ownerUsageCaller, query usage.Query) usage.Response {
	t.Helper()
	// Send a non-UTC offset and require normalized UTC bounds in the response.
	offset := time.FixedZone("fixture west", -5*60*60)
	values := url.Values{
		"node":   {query.NodeID},
		"engine": {query.Engine},
		"isp":    {query.ISPID},
		"group":  {query.Group},
		"from":   {query.From.In(offset).Format(time.RFC3339)},
		"to":     {query.To.In(offset).Format(time.RFC3339)},
	}
	response := call(http.MethodGet, "/api/usage?"+values.Encode(), "", nil, true)
	if response.Code != http.StatusOK {
		t.Fatalf("usage query status = %d; want %d", response.Code, http.StatusOK)
	}
	var envelope struct {
		Data usage.Response `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	data := envelope.Data
	if data.From.Format(time.RFC3339) != query.From.Format(time.RFC3339) ||
		data.To.Format(time.RFC3339) != query.To.Format(time.RFC3339) || data.Group != query.Group {
		t.Fatalf("usage bounds/group = %s to %s / %s; want %s to %s / %s",
			data.From, data.To, data.Group, query.From, query.To, query.Group)
	}
	return data
}

func assertOwnerUsageCalendar(t *testing.T, got usage.Response) {
	t.Helper()
	// Six GiB in the first three UTC days of a 31-day month projects to 62 GiB.
	if got.MonthToDate.Total != 6*usageGiB || got.PreviousMonth.Total != 2*usageGiB || got.ProjectedMonthEnd.Total != 62*usageGiB {
		t.Errorf("month to date / previous / projected = %d/%d/%d; want 6/2/62 GiB",
			got.MonthToDate.Total, got.PreviousMonth.Total, got.ProjectedMonthEnd.Total)
	}
}

func verifyOwnerUsageFilterIsolation(t *testing.T, call ownerUsageCaller, query usage.Query) {
	t.Helper()
	for _, tc := range []struct {
		engine, isp string
		total       int64
	}{
		{"librespeed", usageFixtureISP, 8 * usageGiB},
		{"ookla", usageOtherISP, 16 * usageGiB},
		{"librespeed", usageOtherISP, 0},
	} {
		query.Engine, query.ISPID = tc.engine, tc.isp
		got := requestOwnerUsage(t, call, query)
		if got.Totals.Total != tc.total || got.MonthToDate.Total != tc.total || got.PreviousMonth.Total != 0 {
			t.Errorf("%s/%s selected, current month and previous month = %d/%d/%d; want %d/%d/0",
				tc.engine, tc.isp, got.Totals.Total, got.MonthToDate.Total, got.PreviousMonth.Total, tc.total, tc.total)
		}
	}
}

func verifyUsageReads(t *testing.T, call ownerUsageCaller) {
	t.Helper()
	if response := call(http.MethodGet, "/api/usage?group=month", "", nil, false); response.Code != http.StatusUnauthorized {
		t.Fatalf("usage without session = %d", response.Code)
	}
	response := call(http.MethodGet, "/api/usage?group=month", "", nil, true)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"group":"month"`) || !strings.Contains(response.Body.String(), `"totalBytes":0`) {
		t.Fatalf("usage query = %d %s", response.Code, response.Body.String())
	}
	if response := call(http.MethodGet, "/api/usage?group=hour", "", nil, true); response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid usage group = %d %s", response.Code, response.Body.String())
	}
}

func verifyBudgetWrites(t *testing.T, call ownerUsageCaller) string {
	t.Helper()
	collection := call(http.MethodGet, "/api/usage/budgets", "", nil, true)
	if collection.Code != http.StatusOK || collection.Header().Get("ETag") == "" {
		t.Fatalf("budget collection = %d %s", collection.Code, collection.Body.String())
	}
	firstTag := collection.Header().Get("ETag")
	created := call(http.MethodPut, "/api/usage/budgets/global", `{"monthlyBytes":1000,"action":"pause"}`, map[string]string{"If-Match": firstTag}, true)
	if created.Code != http.StatusOK || created.Header().Get("ETag") == firstTag || !strings.Contains(created.Body.String(), `"scopeKey":"global"`) {
		t.Fatalf("create global budget = %d %s", created.Code, created.Body.String())
	}
	stale := call(http.MethodPut, "/api/usage/budgets/global", `{"monthlyBytes":2000,"action":"widen","widenMultiplier":2}`, map[string]string{"If-Match": firstTag}, true)
	if stale.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale budget update = %d %s", stale.Code, stale.Body.String())
	}
	return created.Header().Get("ETag")
}

func verifyUsageAdvice(t *testing.T, call ownerUsageCaller, node string) {
	t.Helper()
	response := call(http.MethodGet, "/api/usage/advice?node="+node+"&engine=ookla&interval=60", "", nil, true)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"estimatedBytesPerMonth":null`) || !strings.Contains(response.Body.String(), `"measurementAvailable":false`) {
		t.Fatalf("usage advice = %d %s", response.Code, response.Body.String())
	}
}

func verifyBudgetDelete(t *testing.T, call ownerUsageCaller, etag string) {
	t.Helper()
	response := call(http.MethodDelete, "/api/usage/budgets/global", "", map[string]string{"If-Match": etag}, true)
	if response.Code != http.StatusNoContent {
		t.Fatalf("delete budget = %d %s", response.Code, response.Body.String())
	}
}
