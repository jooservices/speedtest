//go:build integration

package metrics_test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jooservices/speedtest/internal/center/metrics"
)

var deliveryNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

var newDeliveryMetrics = []string{"speedtest_notification_deliveries_overdue", "speedtest_notification_oldest_submitted_age_seconds",
	"speedtest_notification_delivery_failures_total", "speedtest_notification_delivery_uncertain_total"}

type observed struct {
	overdue, failures, uncertain int64
	age                          float64
	out, old                     string
}

func mustExec(ctx context.Context, t *testing.T, pool *pgxpool.Pool, sql string, args ...any) int64 {
	t.Helper()
	tag, err := pool.Exec(ctx, sql, args...)
	if err != nil {
		t.Fatal(err)
	}
	return tag.RowsAffected()
}

func observe(ctx context.Context, t *testing.T, pool *pgxpool.Pool, grace time.Duration) observed {
	t.Helper()
	s, err := metrics.Collector{DB: pool, Now: func() time.Time { return deliveryNow }, DeliveryGrace: grace}.Collect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	s.Write(&b)
	if s.OldestSubmittedAgeSeconds < 0 {
		t.Fatalf("negative age %v", s.OldestSubmittedAgeSeconds)
	}
	return observed{s.DeliveriesOverdue, s.DeliveryFailuresTotal, s.DeliveryUncertainTotal, s.OldestSubmittedAgeSeconds, b.String(), oldLines(b.String())}
}

func oldLines(out string) string {
	var kept []string
	for _, line := range strings.Split(out, "\n") {
		if !isNewDeliveryMetric(line) {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

func isNewDeliveryMetric(line string) bool {
	for _, name := range newDeliveryMetrics {
		if strings.Contains(line, name) {
			return true
		}
	}
	return false
}

func TestAC1HoldsVersusOverdueRealDeliverySnapshot(t *testing.T) {
	pool, ctx := openPool(t)
	mustExec(ctx, t, pool, `INSERT INTO notification_deliveries(id,channel,status,attempts,created_at,next_attempt_at)
	 SELECT gen_random_uuid(),v.c,'pending',v.a,$1::timestamptz - interval '48534 seconds',$1::timestamptz + interval '1 hour'
	 FROM (VALUES ('telegram',0,17),('email',13,2)) v(c,a,n), generate_series(1,v.n)`, deliveryNow)
	if o := observe(ctx, t, pool, 0); o.overdue != 0 || o.age != 0 || !strings.Contains(o.old, "speedtest_") {
		t.Fatalf("holds counted as overdue: %+v", o)
	}
	for _, c := range []struct {
		grace time.Duration
		secs  int
		want  int64
	}{{0, 600, 0}, {0, 601, 1}, {20 * time.Minute, 601, 0}, {20 * time.Minute, 1200, 0}, {20 * time.Minute, 1201, 1}} {
		mustExec(ctx, t, pool, `UPDATE notification_deliveries SET next_attempt_at=$1::timestamptz - $2 * interval '1 second'
		 WHERE id=(SELECT id FROM notification_deliveries WHERE channel='email' ORDER BY id LIMIT 1)`, deliveryNow, c.secs)
		if o := observe(ctx, t, pool, c.grace); o.overdue != c.want {
			t.Fatalf("grace %v at -%ds: overdue %d want %d", c.grace, c.secs, o.overdue, c.want)
		}
	}
	if o := observe(ctx, t, pool, 0); !strings.Contains(o.out, "speedtest_notification_deliveries_overdue 1") {
		t.Fatal(o.out)
	}
}

func insertSubmitted(ctx context.Context, t *testing.T, pool *pgxpool.Pool, submittedAt any) string {
	t.Helper()
	var id string
	err := pool.QueryRow(ctx, `INSERT INTO notification_deliveries(id,channel,status,attempts,created_at,last_attempt,next_attempt_at,
	 submitted_at,service_route,service_may_have_posted,service_receipt_id,service_text)
	 VALUES (gen_random_uuid(),'telegram','submitted',1,$1::timestamptz - interval '1 hour',$1::timestamptz - interval '60 seconds',
	 $1::timestamptz + interval '5 minutes',$2::timestamptz,true,true,gen_random_uuid(),NULL) RETURNING id::text`, deliveryNow, submittedAt).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestAC2DelayedReceiptRealDeliverySnapshot(t *testing.T) {
	pool, ctx := openPool(t)
	insertSubmitted(ctx, t, pool, nil)
	insertSubmitted(ctx, t, pool, deliveryNow.Add(30*time.Second))
	if o := observe(ctx, t, pool, 0); o.age != 0 {
		t.Fatalf("NULL/future submitted_at gave age %v", o.age)
	}
	id := insertSubmitted(ctx, t, pool, deliveryNow.Add(-900*time.Second))
	mustExec(ctx, t, pool, `UPDATE notification_deliveries SET attempts=attempts+1,last_attempt=$1::timestamptz - interval '5 seconds',
	 next_attempt_at=$1::timestamptz + interval '10 minutes' WHERE id=$2::uuid`, deliveryNow, id)
	if o := observe(ctx, t, pool, 0); o.age != 900 || o.overdue != 0 || !strings.Contains(o.out, "speedtest_notification_oldest_submitted_age_seconds 900") {
		t.Fatalf("first submitted age not persisted: %+v", o)
	}
	mustExec(ctx, t, pool, `UPDATE notification_deliveries SET status='sent' WHERE id=$1::uuid`, id)
	if o := observe(ctx, t, pool, 0); o.age != 0 {
		t.Fatalf("terminal row still aged: %v", o.age)
	}
}

func setTransitions(ctx context.Context, t *testing.T, pool *pgxpool.Pool, failed, uncertain int64) {
	t.Helper()
	if n := mustExec(ctx, t, pool, `UPDATE notification_delivery_transitions SET total=CASE outcome WHEN 'failed' THEN $1::bigint ELSE $2::bigint END
	 WHERE outcome IN ('failed','uncertain')`, failed, uncertain); n != 2 {
		t.Fatalf("transition rows %d, want seeded 2", n)
	}
}

func insertFailed(ctx context.Context, t *testing.T, pool *pgxpool.Pool) {
	mustExec(ctx, t, pool, `INSERT INTO notification_deliveries(id,channel,status,attempts,created_at,last_attempt,next_attempt_at)
	 VALUES (gen_random_uuid(),'email','failed',13,$1::timestamptz - interval '48534 seconds',
	 $1::timestamptz - interval '60 seconds',$1::timestamptz - interval '60 seconds')`, deliveryNow)
}

func TestAC3DurableFailureCounterRealDeliverySnapshot(t *testing.T) {
	pool, ctx := openPool(t)
	if o := observe(ctx, t, pool, 0); o.failures != 0 || o.uncertain != 0 {
		t.Fatalf("migration seed not zero: %+v", o)
	}
	insertFailed(ctx, t, pool)
	setTransitions(ctx, t, pool, 1, 0)
	before := observe(ctx, t, pool, 0)
	mustExec(ctx, t, pool, `DELETE FROM notification_deliveries WHERE status='failed'`)
	insertFailed(ctx, t, pool)
	setTransitions(ctx, t, pool, 2, 1)
	after := observe(ctx, t, pool, 0)
	if before.failures != 1 || after.failures != 2 || after.uncertain != 1 || after.old != before.old {
		t.Fatalf("before %+v after %+v", before, after)
	}
	for _, want := range []string{"speedtest_notification_delivery_failures_total 2", "speedtest_notification_delivery_uncertain_total 1"} {
		if !strings.Contains(after.out, want) {
			t.Fatalf("missing %q in:\n%s", want, after.out)
		}
	}
}
