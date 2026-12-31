package alerts

import (
	"context"
	"time"
)

// summaryEventLimit is the newest unacknowledged events a bootstrap summary transports.
const summaryEventLimit = 6

// badgeResolvedWindow is how long a resolved unacknowledged non-info event stays in the badge.
const badgeResolvedWindow = 72 * time.Hour

// Summary is the bounded bootstrap for alert attention.
// Events are the newest summaryEventLimit unacknowledged rows, ordered by ts then id descending.
// OpenCount counts every unacknowledged row. BadgeCount counts every unacknowledged row whose
// severity is not info and whose resolution is absent or strictly newer than now minus
// badgeResolvedWindow. Neither count applies an activity display range. The badge threshold uses
// Store.Now when it is set.
type Summary struct {
	Events     []Event `json:"events"`
	OpenCount  int     `json:"openCount"`
	BadgeCount int     `json:"badgeCount"`
}

// Summary returns one bounded page of unacknowledged events and the two exact counts.
// The page reuses ListEvents' filter and scan. All three reads run in one repeatable-read,
// read-only transaction so a concurrent acknowledgement cannot mix the counts and the page.
func (s *Store) Summary(ctx context.Context) (Summary, error) {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return Summary{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY"); err != nil {
		return Summary{}, err
	}
	events, openCount, err := listEvents(ctx, tx, EventFilter{Unacked: "true"}, 1, summaryEventLimit)
	if err != nil {
		return Summary{}, err
	}
	cutoff := s.now().Add(-badgeResolvedWindow)
	var badgeCount int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM alert_events
		WHERE acked = false AND severity <> 'info'
		  AND (resolved_at IS NULL OR resolved_at > $1::timestamptz)`, cutoff).Scan(&badgeCount); err != nil {
		return Summary{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Summary{}, err
	}
	return Summary{Events: events, OpenCount: openCount, BadgeCount: badgeCount}, nil
}
