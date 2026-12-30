//go:build integration

package stats

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestStatisticsQueriesFilterMultipleISPsIntegration(t *testing.T) {
	pool, ctx, store := openStatsIntegrationStore(t)
	from := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)
	seedStatsISPs(t, ctx, pool, from)
	for _, fixture := range []struct {
		id   string
		want float64
	}{{statsISPA, 100}, {statsISPB, 900}} {
		q := Query{NodeIDs: []string{statsISPNode}, NodesSet: true, ISPIDs: []string{fixture.id}, ISPsSet: true,
			From: from, To: from.Add(6 * time.Hour), PreviousFrom: from.Add(-6 * time.Hour), PreviousTo: from,
			Metric: Download, Timezone: "UTC", Bucket: "hour", Bins: 2}
		assertStatsISPFilter(t, store, ctx, q, fixture.want)
	}
	t.Log("PASS: summary, series, trend, hour-of-day, heatmap and distribution isolate two ISP rows")
}

const (
	statsISPNode = "00000000-0000-4000-8000-0000000000e1"
	statsISPA    = "00000000-0000-4000-8000-0000000000e2"
	statsISPB    = "00000000-0000-4000-8000-0000000000e3"
)

func seedStatsISPs(t *testing.T, ctx context.Context, pool *pgxpool.Pool, from time.Time) {
	t.Helper()
	for _, query := range []string{
		`INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps) VALUES ('` + statsISPNode + `','ISP-filter-node',1000,100)`,
		`INSERT INTO isps(id,asn,organisation,name) VALUES ('` + statsISPA + `',64510,'Provider A','Provider A'),('` + statsISPB + `',64511,'Provider B','Provider B')`,
		`INSERT INTO ip_addresses(ip,isp_id) VALUES ('203.0.113.201','` + statsISPA + `'),('203.0.113.202','` + statsISPB + `')`,
	} {
		if _, err := pool.Exec(ctx, query); err != nil {
			t.Fatal("seed ISP filter data:", err)
		}
	}
	for i, fixture := range []struct {
		id, ispID, ip string
		down          float64
	}{{"00000000-0000-4000-8000-0000000000e4", statsISPA, "203.0.113.201", 100}, {"00000000-0000-4000-8000-0000000000e5", statsISPB, "203.0.113.202", 900}} {
		if _, err := pool.Exec(ctx, `INSERT INTO results(id,node_id,ts,status,down_mbps,up_mbps,ping_ms,jitter_ms,loss_percent,server_id,server,ip,threads,isp_id)
			VALUES ($1,$2,$3,'ok',$4,10,$7,2,0.1,1,'{"id":1,"name":"fixture"}'::jsonb,$5,4,$6)`, fixture.id, statsISPNode, from.Add(time.Hour+time.Duration(i)*time.Minute), fixture.down, fixture.ip, fixture.ispID, fixture.down/10); err != nil {
			t.Fatal("seed ISP result:", err)
		}
	}
}

func assertStatsISPFilter(t *testing.T, store *Store, ctx context.Context, q Query, want float64) {
	t.Helper()
	assertFilteredSummary(t, store, ctx, q, want)
	assertFilteredSeries(t, store, ctx, q, want)
	assertFilteredTrend(t, store, ctx, q, want)
	assertFilteredHours(t, store, ctx, q, want)
	assertFilteredHeatmap(t, store, ctx, q, want)
	assertFilteredDistribution(t, store, ctx, q)
}

func assertFilteredSummary(t *testing.T, store *Store, ctx context.Context, q Query, want float64) {
	t.Helper()
	rows, err := store.Summary(ctx, q)
	if err != nil || len(rows) != 1 || rows[0].Current.Count != 1 || rows[0].Current.Down.Mean == nil || *rows[0].Current.Down.Mean != want {
		t.Fatalf("summary filtered to %v: %+v %v", q.ISPIDs, rows, err)
	}
	overview, err := store.SummaryOverview(ctx, q)
	if err != nil || overview.Current.Ping == nil || *overview.Current.Ping != want/10 {
		t.Fatalf("overview ping escaped ISP-id scope %v: %+v %v", q.ISPIDs, overview, err)
	}
}

func assertFilteredSeries(t *testing.T, store *Store, ctx context.Context, q Query, want float64) {
	t.Helper()
	rows, err := store.Series(ctx, q, false, 2)
	if err != nil || len(rows) != 1 || rows[0].Summary.N != 1 || *rows[0].Summary.Mean != want {
		t.Fatalf("series filtered to %v: %+v %v", q.ISPIDs, rows, err)
	}
}

func assertFilteredTrend(t *testing.T, store *Store, ctx context.Context, q Query, want float64) {
	t.Helper()
	rows, err := store.Trend(ctx, q)
	if err != nil || len(rows) != 1 || rows[0].Summary.N != 1 || *rows[0].Summary.Mean != want {
		t.Fatalf("trend filtered to %v: %+v %v", q.ISPIDs, rows, err)
	}
}

func assertFilteredHours(t *testing.T, store *Store, ctx context.Context, q Query, want float64) {
	t.Helper()
	rows, err := store.HourOfDay(ctx, q)
	if err != nil || len(rows) != 1 || rows[0].Hours[1].Count != 1 || rows[0].Hours[1].Value == nil || *rows[0].Hours[1].Value != want {
		t.Fatalf("hour-of-day filtered to %v: %+v %v", q.ISPIDs, rows, err)
	}
}

func assertFilteredHeatmap(t *testing.T, store *Store, ctx context.Context, q Query, want float64) {
	t.Helper()
	heat, err := store.Heatmap(ctx, q, statsISPNode)
	if err != nil {
		t.Fatal("heatmap filtered query:", err)
	}
	for _, cell := range heat.Cells {
		if cell.Count == 1 && cell.Value != nil && *cell.Value == want {
			return
		}
	}
	t.Fatalf("heatmap lacks ISP value %.0f: %+v", want, heat.Cells)
}

func assertFilteredDistribution(t *testing.T, store *Store, ctx context.Context, q Query) {
	t.Helper()
	rows, err := store.Distribution(ctx, q)
	if err != nil || len(rows) != 1 || rows[0].Count != 1 {
		t.Fatalf("distribution filtered to %v: %+v %v", q.ISPIDs, rows, err)
	}
}

func TestAC3SummaryKeepsEmptyPeriodsAndNodesIntegration(t *testing.T) {
	pool, ctx, store := openStatsIntegrationStore(t)
	from := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)
	seedStatsISPs(t, ctx, pool, from)
	const emptyNode = "00000000-0000-4000-8000-0000000000e6"
	if _, err := pool.Exec(ctx, `INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps) VALUES ($1,'ISP-filter-empty',1000,100)`, emptyNode); err != nil {
		t.Fatal("seed empty node:", err)
	}
	base := Query{NodeIDs: []string{statsISPNode, emptyNode}, NodesSet: true, From: from, To: from.Add(6 * time.Hour),
		PreviousFrom: from.Add(-6 * time.Hour), PreviousTo: from, Metric: Download, Timezone: "UTC"}
	summaries := func(t *testing.T, q Query) map[string]SummaryComparison {
		t.Helper()
		rows, err := store.Summary(ctx, q)
		if err != nil || len(rows) != 2 {
			t.Fatalf("summary must keep both selected nodes: %+v %v", rows, err)
		}
		byNode := map[string]SummaryComparison{}
		for _, row := range rows {
			byNode[row.NodeID] = row
		}
		if _, present := byNode[statsISPNode]; !present {
			t.Fatalf("summary omitted populated node: %+v", rows)
		}
		if _, present := byNode[emptyNode]; !present {
			t.Fatalf("summary omitted empty node: %+v", rows)
		}
		return byNode
	}
	requireEmpty := func(t *testing.T, label string, s NodeSummary) {
		t.Helper()
		if s.Count != 0 || s.OK != 0 || s.Failed != 0 || s.RateLimited != 0 || s.IPCount != 0 || s.Down.N != 0 ||
			s.Down.Mean != nil || s.Down.Min != nil || s.Down.Max != nil || s.Down.Std != nil ||
			s.SuccessRate != nil || s.DownPct != nil || s.Stability != nil {
			t.Fatalf("%s must be zero-count with null metrics: %+v", label, s)
		}
	}
	t.Run("present and empty periods", func(t *testing.T) {
		got := summaries(t, base)
		cur := got[statsISPNode].Current
		if cur.Count != 2 || cur.IPCount != 2 || cur.Down.N != 2 || cur.Down.Mean == nil || *cur.Down.Mean != 500 || cur.SuccessRate == nil {
			t.Fatalf("populated current period = %+v", cur)
		}
		requireEmpty(t, "populated node previous period", got[statsISPNode].Previous)
		requireEmpty(t, "empty node current period", got[emptyNode].Current)
		requireEmpty(t, "empty node previous period", got[emptyNode].Previous)
	})
	for name, scope := range map[string]func(*Query){
		"explicit engine without results": func(q *Query) { q.Engine = "librespeed" },
		"named ISP without matches":       func(q *Query) { q.ISP = "No Such Provider" },
		"empty ISP UUID scope":            func(q *Query) { q.ISPsSet, q.ISPIDs = true, []string{} },
	} {
		t.Run(name, func(t *testing.T) {
			q := base
			scope(&q)
			for id, row := range summaries(t, q) {
				requireEmpty(t, id+" current", row.Current)
				requireEmpty(t, id+" previous", row.Previous)
			}
		})
	}

	t.Run("half-open overlapping periods", func(t *testing.T) {
		q := base
		q.From = from.Add(time.Hour)
		// The second ISP fixture is exactly at To and belongs to neither period.
		q.To = q.From.Add(time.Minute)
		q.PreviousTo = q.To
		row := summaries(t, q)[statsISPNode]
		for _, period := range []NodeSummary{row.Current, row.Previous} {
			if period.Count != 1 || period.Down.N != 1 || period.Down.Mean == nil || *period.Down.Mean != 100 {
				t.Fatalf("expected only the result inside both windows: %+v", period)
			}
		}
	})
	t.Run("primary engine per node", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `UPDATE nodes SET primary_engine = 'librespeed' WHERE id = $1`, emptyNode); err != nil {
			t.Fatal("set second node engine:", err)
		}
		result, err := pool.Exec(ctx, `INSERT INTO results(id,node_id,ts,status,down_mbps,up_mbps,ping_ms,jitter_ms,loss_percent,server_id,server,ip,threads,engine)
			SELECT $1,$2,ts,status,down_mbps,up_mbps,ping_ms,jitter_ms,loss_percent,server_id,server,ip,threads,'librespeed'
			FROM results WHERE node_id = $3 ORDER BY ts,id LIMIT 1`,
			"00000000-0000-4000-8000-0000000000e7", emptyNode, statsISPNode)
		if err != nil || result.RowsAffected() != 1 {
			t.Fatalf("seed LibreSpeed result: %v, %v", result, err)
		}
		rows := summaries(t, base)
		ookla := rows[statsISPNode].Current
		librespeed := rows[emptyNode].Current
		if ookla.Count != 2 || librespeed.Count != 1 || librespeed.Down.Mean == nil || *librespeed.Down.Mean != 100 {
			t.Fatalf("expected both primary engines in one response: Ookla %+v, LibreSpeed %+v", ookla, librespeed)
		}
	})
}

func TestAC3TrendScopedBucketsAndPeriodSummaryIntegration(t *testing.T) {
	pool, ctx, store := openStatsIntegrationStore(t)
	// Local midnight and the skipped 02:00 bucket on the New York spring transition.
	from := time.Date(2026, 3, 8, 5, 0, 0, 0, time.UTC)
	to := from.Add(4 * time.Hour)
	seedStatsISPs(t, ctx, pool, from)
	const empty = "00000000-0000-4000-8000-0000000000ed"
	if _, err := pool.Exec(ctx, `INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps) VALUES ($1,'No trend results',100,50)`, empty); err != nil {
		t.Fatal("seed empty node:", err)
	}
	for _, fixture := range []struct {
		id, engine, status string
		at                 time.Time
	}{
		{"00000000-0000-4000-8000-0000000000ea", "ookla", "ok", to},
		{"00000000-0000-4000-8000-0000000000eb", "librespeed", "ok", from.Add(2 * time.Hour)},
		{"00000000-0000-4000-8000-0000000000ec", "ookla", "degraded", from.Add(3 * time.Hour)},
	} {
		row, err := pool.Exec(ctx, `INSERT INTO results(id,node_id,ts,status,down_mbps,up_mbps,ping_ms,server_id,server,threads,engine,ip,isp_id)
			SELECT $1,node_id,$2,$3,700,up_mbps,ping_ms,server_id,server,threads,$4,ip,isp_id
			FROM results WHERE id='00000000-0000-4000-8000-0000000000e4'`, fixture.id, fixture.at, fixture.status, fixture.engine)
		if err != nil || row.RowsAffected() != 1 {
			t.Fatalf("seed scope control: %v, %v", row, err)
		}
	}
	query := Query{NodeIDs: []string{statsISPNode, empty}, NodesSet: true, From: from, To: to,
		Metric: Download, Engine: "ookla", ISPIDs: []string{statsISPA}, ISPsSet: true,
		Timezone: "America/New_York", Bucket: "hour"}
	got, err := store.Trend(ctx, query)
	if err != nil || len(got) != 2 {
		t.Fatalf("trend = %+v, err=%v", got, err)
	}
	for _, series := range got {
		if series.NodeID == nil || len(series.Points) != 4 {
			t.Fatalf("trend scaffold = %+v", series)
		}
		for i, point := range series.Points {
			if want := from.Add(time.Duration(i) * time.Hour); !point.TS.Equal(want) {
				t.Fatalf("bucket %d = %s, want %s", i, point.TS, want)
			}
			if *series.NodeID == statsISPNode && i == 1 {
				if point.Count != 1 || point.Value == nil || *point.Value != 100 {
					t.Fatalf("scoped measurement = %+v", point)
				}
			} else if point.Count != 0 || point.Value != nil {
				t.Fatalf("empty bucket = %+v", point)
			}
		}
		summary := series.Summary
		if *series.NodeID == empty {
			if summary.N != 0 || summary.Mean != nil || summary.P50 != nil {
				t.Fatalf("empty series summary = %+v", summary)
			}
		} else if *series.NodeID != statsISPNode || summary.N != 1 || summary.Mean == nil || *summary.Mean != 100 ||
			summary.P50 == nil || *summary.P50 != 100 {
			t.Fatalf("scoped period summary = %+v", summary)
		}
	}
}
