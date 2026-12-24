package ownerapi

import (
	"testing"

	"github.com/jooservices/speedtest/internal/center/dashboard"
)

func TestAC3DashboardResultFilterKeepsTheSameQuery(t *testing.T) {
	got := dashboardResultFilter(dashboard.ResultFilter{Engine: "ookla", Sort: "ts", Dir: "desc"})
	if got.Engine != "ookla" || got.Sort != "ts" || got.Dir != "desc" {
		t.Fatalf("copied fields = %+v", got)
	}
	if dashboardFilterAddsConstraints(got) {
		t.Fatalf("dashboard filter added constraints: %+v", got)
	}
}

func dashboardFilterAddsConstraints(got ResultFilter) bool {
	return dashboardFilterAddsScope(got) || dashboardFilterAddsRange(got)
}

func dashboardFilterAddsScope(got ResultFilter) bool {
	return got.AllEngines || got.NodesSet || got.Nodes != nil || got.ISPsSet || got.ISPs != nil
}

func dashboardFilterAddsRange(got ResultFilter) bool {
	return !got.From.IsZero() || !got.To.IsZero() || got.Status != "" || got.FailureClass != "" || got.Query != "" || got.MinDown != nil || got.MaxDown != nil
}
