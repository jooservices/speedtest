package budget

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// pacingRowDB answers the pacing read with one fixed state.
type pacingRowDB struct{ state pacingState }

func (pacingRowDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

func (db pacingRowDB) QueryRow(context.Context, string, ...any) pgx.Row { return db }

func (db pacingRowDB) Scan(dest ...any) error {
	*dest[0].(*bool) = db.state.blocked
	*dest[1].(*int) = db.state.requests
	*dest[2].(*int) = db.state.minuteRequests
	*dest[3].(*int) = db.state.windowRequests
	*dest[4].(**int) = db.state.allowance
	*dest[5].(**time.Time) = db.state.next
	return nil
}

func TestPacingDelayAtLowRates(t *testing.T) {
	now := time.Date(2026, 1, 1, 2, 0, 20, 0, time.UTC)
	at := func(d time.Duration) *time.Time { next := now.Add(d); return &next }
	one := 1
	for name, tc := range map[string]struct {
		rate     int
		state    pacingState
		delay    time.Duration
		waitable bool
	}{
		"1/min, slot outlasts the minute": {1, pacingState{requests: 1, minuteRequests: 1, windowRequests: 1,
			next: at(60010 * time.Millisecond)}, 60010 * time.Millisecond, true},
		"2/min, minute outlasts the slot": {2, pacingState{requests: 2, minuteRequests: 2, windowRequests: 2,
			next: at(30 * time.Second)}, 40 * time.Second, true},
		"lowered allowance": {60, pacingState{windowRequests: 1, allowance: &one}, 40 * time.Second, true},
		"cooldown":          {1, pacingState{blocked: true}, 0, false},
		"daily cap":         {1, pacingState{requests: 8}, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			store := NewPostgresStore(pacingRowDB{tc.state})
			store.databaseNow = func(context.Context, DB) (time.Time, error) { return now, nil }
			broker, err := New(map[string]Limit{
				"paced":  {PerMinute: tc.rate, PerDay: 10, DatabaseClock: true},
				"window": {PerMinute: tc.rate, MinuteWindow: true, DatabaseClock: true},
			}, store, 0.2)
			if err != nil {
				t.Fatal(err)
			}
			delay, waitable, err := broker.PacingDelay(t.Context(), Background, "paced", "window")
			if err != nil || delay != tc.delay || waitable != tc.waitable {
				t.Fatalf("delay=%v waitable=%t error=%v; want %v and %t", delay, waitable, err, tc.delay, tc.waitable)
			}
		})
	}
}
