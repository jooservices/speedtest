package ownerapi

import (
	"context"

	"github.com/jooservices/speedtest/internal/center/dashboard"
)

// ListForDashboard answers the dashboard snapshot's latest-results port.
func (s *Store) ListForDashboard(ctx context.Context, f dashboard.ResultFilter, page, size int) ([]map[string]any, int, error) {
	return s.ListResults(ctx, dashboardResultFilter(f), page, size)
}

func dashboardResultFilter(f dashboard.ResultFilter) ResultFilter {
	return ResultFilter{Engine: f.Engine, Sort: f.Sort, Dir: f.Dir}
}
