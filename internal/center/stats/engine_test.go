package stats

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

type engineQueryRecorder struct {
	sql  string
	args []any
}

func (r *engineQueryRecorder) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	r.sql, r.args = sql, args
	return nil, errors.New("query fixture")
}
func (*engineQueryRecorder) QueryRow(context.Context, string, ...any) pgx.Row {
	panic("unexpected QueryRow")
}

func TestQueryScopesEngineBeforeAggregation(t *testing.T) {
	for _, name := range []string{"", "ookla", "librespeed"} {
		recorder := &engineQueryRecorder{}
		store := &Store{DB: recorder}
		_, err := store.query(t.Context(), Query{Engine: name, ISP: "Example ISP"}, "SELECT $2, $1 FROM nodes n LEFT JOIN results r ON r.node_id = n.id", 1, 2)
		if err == nil || !strings.Contains(recorder.sql, "r.engine = COALESCE(NULLIF($3::text,''),n.primary_engine)") || !strings.Contains(recorder.sql, "lower($4::text)") || strings.Contains(recorder.sql, "Example ISP") || len(recorder.args) != 4 || recorder.args[2] != name || recorder.args[3] != "Example ISP" {
			t.Fatal(recorder, err)
		}
	}
	recorder := &engineQueryRecorder{}
	_, err := (&Store{DB: recorder}).query(t.Context(), Query{}, "SELECT * FROM nodes n LEFT JOIN results r ON r.node_id = n.id")
	if err == nil || !strings.Contains(recorder.sql, "$1::text") || len(recorder.args) != 2 || recorder.args[1] != "" {
		t.Fatal(recorder, err)
	}
}

func TestOverviewSQLScopesBothNodeAndFleetResultJoins(t *testing.T) {
	q := Query{Engine: "ookla", ISP: "example isp"}
	sql, args := scopedQuery(q, overviewSQL(q), nil, 1, 2, 3, 4)
	if count := strings.Count(sql, "r.engine = COALESCE(NULLIF($6::text,''),n.primary_engine)"); count != 2 {
		t.Fatalf("expected engine scope in both result joins, found %d", count)
	}
	if count := strings.Count(sql, "lower($7::text)"); count != 2 {
		t.Fatalf("expected ISP scope in both result joins, found %d", count)
	}
	if len(args) != 7 || args[5] != "ookla" || args[6] != "example isp" {
		t.Fatalf("overview SQL placeholders/args mismatch: count=%d", len(args))
	}
}

func TestOverviewSQLInlinesSelectedNodesOnlyForUnfilteredAllNodes(t *testing.T) {
	inlined := overviewSQL(Query{})
	for _, clause := range []string{"WITH selected_nodes AS NOT MATERIALIZED (", "fleet AS MATERIALIZED ("} {
		if !strings.Contains(inlined, clause) {
			t.Fatalf("unfiltered all-nodes overview SQL lacks %q", clause)
		}
	}
	wantOriginal := strings.Replace(inlined, "WITH selected_nodes AS NOT MATERIALIZED (", "WITH selected_nodes AS (", 1)
	if !strings.Contains(wantOriginal, "WITH selected_nodes AS (") || strings.Contains(wantOriginal, "NOT MATERIALIZED") {
		t.Fatal("failed to derive expected original overview SQL")
	}
	for name, q := range map[string]Query{
		"engine filter":     {Engine: "ookla"},
		"isp filter":        {ISP: "example isp"},
		"isp id filter":     {ISPsSet: true, ISPIDs: []string{"00000000-0000-4000-8000-000000000001"}},
		"isp id empty set":  {ISPsSet: true},
		"selected node ids": {NodesSet: true, NodeIDs: []string{"00000000-0000-4000-8000-000000000001"}},
		"combined filters":  {Engine: "ookla", ISP: "example isp", NodesSet: true, NodeIDs: []string{"00000000-0000-4000-8000-000000000001"}},
	} {
		got := overviewSQL(q)
		if got != wantOriginal {
			t.Fatalf("%s overview SQL drifted from original materialized selected_nodes form", name)
		}
	}
}

func TestSummarySQLDoesNotComputeFleetMetrics(t *testing.T) {
	sql, args := scopedQuery(Query{Engine: "ookla", ISP: "example isp"}, summarySQL(), nil, 1, 2, 3, 4)
	if strings.Contains(sql, "fleet AS MATERIALIZED") || strings.Contains(sql, "node_ip_history") {
		t.Fatal("statistics summary must not compute dashboard-only fleet metrics")
	}
	if count := strings.Count(sql, "r.engine = COALESCE(NULLIF($6::text,''),n.primary_engine)"); count != 1 {
		t.Fatalf("expected one scoped result join, found %d", count)
	}
	if len(args) != 7 {
		t.Fatalf("summary SQL placeholders/args mismatch: count=%d", len(args))
	}
}
