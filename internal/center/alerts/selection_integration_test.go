//go:build integration

package alerts_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jooservices/speedtest/internal/center/alerts"
)

// The principals and Idempotency-Keys below are synthetic, non-sensitive test values.
const (
	ackPrincipal      = "synthetic-principal-a"
	ackOtherPrincipal = "synthetic-principal-b"
	ackRetryKey       = "synthetic-ack-retry-1"
	ackDistinctKey    = "synthetic-ack-retry-2"
	ackIdemNodeID     = "5a0e4c2d-1111-4000-8000-000000000001"
	ackSelectedKind   = "alerts-acknowledge-selected"
)

type ackOutcome struct {
	job      string
	count    int
	replayed bool
	err      error
}

type ackIdemFixture struct {
	ctx   context.Context
	pool  *pgxpool.Pool
	store *alerts.Store
	scope alerts.EventFilter
	ids   []string
}

func TestAcknowledgeSelectedIdempotencyIntegration(t *testing.T) {
	f := newAckIdemFixture(t)
	chosen := slices.Clone(f.ids[:4])
	first := concurrentAckRetries(t, f, chosen)
	reversed := slices.Clone(chosen)
	slices.Reverse(reversed)
	assertAckReplay(t, f, reversed, first)
	assertAckRejected(t, f, chosen)
	assertAckDistinctNoOps(t, f, chosen, first)
	assertAckRecordsSealed(t, f, first)
}

func newAckIdemFixture(t *testing.T) ackIdemFixture {
	t.Helper()
	pool, ctx := integrationDB(t)
	store := integrationAlertStore(t, pool)
	if len(store.AppKey) != 32 {
		t.Fatal("the alert store fixture must carry a 32-byte key so idempotency records are encrypted")
	}
	asOf := time.Date(2026, time.February, 1, 9, 0, 0, 0, time.UTC)
	addNode(t, ctx, pool, ackIdemNodeID, "JOOST-225 idempotency fixture", asOf.AddDate(-1, 0, 0), 60)
	fixture := make([]ackFixtureEvent, 0, 6)
	ids := make([]string, 0, 6)
	for i := 1; i <= 6; i++ {
		id := fmt.Sprintf("5a0e4c2d-2222-4000-8000-%012d", i)
		fixture = append(fixture, ackFixtureEvent{id: id, ts: asOf.Add(-time.Duration(i) * time.Minute), ongoing: true})
		ids = append(ids, id)
	}
	insertAckFixture(t, ctx, pool, ackIdemNodeID, fixture)
	f := ackIdemFixture{ctx: ctx, pool: pool, store: store, scope: alerts.EventFilter{State: "all", NodeID: ackIdemNodeID, AsOf: asOf}, ids: ids}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, _, err := store.AcknowledgeSelected(cancelled, ackPrincipal, ackRetryKey, f.scope, ids[:1]); err == nil {
		t.Fatal("a cancelled confirmation must fail")
	}
	if ackJobCount(t, f, "") != 0 || scalar(t, ctx, pool, `SELECT count(*) FROM api_idempotency`) != 0 || len(ackedEventIDs(t, ctx, pool, ackIdemNodeID)) != 0 {
		t.Fatal("a cancelled confirmation must leave no job, idempotency record or acknowledgement")
	}
	return f
}

// ackJobCount counts selective acknowledgement jobs, optionally only those with status.
func ackJobCount(t *testing.T, f ackIdemFixture, status string) int {
	t.Helper()
	return scalar(t, f.ctx, f.pool, `SELECT count(*) FROM maintenance_jobs WHERE kind=$1 AND ($2::text='' OR status=$2::text)`, ackSelectedKind, status)
}

// concurrentAckRetries sends one confirmation under one key from several goroutines at once, half of them listing the
// IDs in reverse. Exactly one may run; the rest must replay its job and count.
func concurrentAckRetries(t *testing.T, f ackIdemFixture, chosen []string) ackOutcome {
	t.Helper()
	outcomes := runConcurrentAckRetries(t, f, chosen)
	fresh := countFreshAckOutcomes(t, outcomes, len(chosen))
	want := slices.Clone(chosen)
	slices.Sort(want)
	if fresh != 1 || ackJobCount(t, f, "succeeded") != 1 || !slices.Equal(ackedEventIDs(t, f.ctx, f.pool, ackIdemNodeID), want) {
		t.Fatalf("concurrent retries must run once: fresh=%d jobs=%d", fresh, ackJobCount(t, f, ""))
	}
	return outcomes[0]
}

// runConcurrentAckRetries releases six retries of one confirmation at once, alternating the ID order.
func runConcurrentAckRetries(t *testing.T, f ackIdemFixture, chosen []string) []ackOutcome {
	t.Helper()
	outcomes := make([]ackOutcome, 6)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range outcomes {
		order := slices.Clone(chosen)
		if i%2 == 1 {
			slices.Reverse(order)
		}
		wg.Add(1)
		go func(out *ackOutcome) {
			defer wg.Done()
			<-start
			out.job, out.count, out.replayed, out.err = f.store.AcknowledgeSelected(f.ctx, ackPrincipal, ackRetryKey, f.scope, order)
		}(&outcomes[i])
	}
	close(start)
	wg.Wait()
	return outcomes
}

// countFreshAckOutcomes checks every retry agreed on one job and count and returns how many were not replays.
func countFreshAckOutcomes(t *testing.T, outcomes []ackOutcome, wantCount int) int {
	t.Helper()
	fresh := 0
	for _, out := range outcomes {
		if out.err != nil || out.job == "" || out.job != outcomes[0].job || out.count != wantCount {
			t.Fatalf("concurrent retries diverged: %+v", outcomes)
		}
		if !out.replayed {
			fresh++
		}
	}
	return fresh
}

func assertAckReplay(t *testing.T, f ackIdemFixture, ids []string, first ackOutcome) {
	t.Helper()
	upper := make([]string, 0, len(ids))
	for _, id := range ids {
		upper = append(upper, strings.ToUpper(id))
	}
	job, count, replayed, err := f.store.AcknowledgeSelected(f.ctx, ackPrincipal, ackRetryKey, f.scope, upper)
	if err != nil || !replayed || job != first.job || count != first.count || ackJobCount(t, f, "") != 1 {
		t.Fatalf("a reordered retry must replay the original: job=%q count=%d replayed=%v err=%v", job, count, replayed, err)
	}
}

func assertAckRejected(t *testing.T, f ackIdemFixture, chosen []string) {
	t.Helper()
	before := ackedEventIDs(t, f.ctx, f.pool, ackIdemNodeID)
	later := f.scope
	later.AsOf = later.AsOf.Add(time.Second)
	conflicts := []struct {
		name  string
		scope alerts.EventFilter
		ids   []string
	}{{"different IDs", f.scope, f.ids[4:]}, {"an added ID", f.scope, append(slices.Clone(chosen), f.ids[4])}, {"a different asOf", later, chosen}}
	for _, tc := range conflicts {
		if _, _, _, err := f.store.AcknowledgeSelected(f.ctx, ackPrincipal, ackRetryKey, tc.scope, tc.ids); !errors.Is(err, alerts.ErrConflict) {
			t.Fatalf("%s under a used key: err=%v, want ErrConflict", tc.name, err)
		}
	}
	for _, input := range [][2]string{{ackPrincipal, ""}, {ackPrincipal, strings.Repeat("k", 129)}, {"", ackDistinctKey}} {
		if _, _, _, err := f.store.AcknowledgeSelected(f.ctx, input[0], input[1], f.scope, f.ids[4:]); !errors.Is(err, alerts.ErrInvalid) {
			t.Fatalf("principal=%q key length %d: err=%v, want ErrInvalid", input[0], len(input[1]), err)
		}
	}
	if !slices.Equal(ackedEventIDs(t, f.ctx, f.pool, ackIdemNodeID), before) || ackJobCount(t, f, "") != 1 {
		t.Fatal("a rejected confirmation must not acknowledge anything or record a job")
	}
}

// assertAckDistinctNoOps checks that another key, or the same key for another principal, runs normally: a new job
// that changes nothing because the events are already acknowledged.
func assertAckDistinctNoOps(t *testing.T, f ackIdemFixture, chosen []string, first ackOutcome) {
	t.Helper()
	seen := map[string]bool{first.job: true}
	for _, call := range [][2]string{{ackPrincipal, ackDistinctKey}, {ackOtherPrincipal, ackRetryKey}} {
		job, count, replayed, err := f.store.AcknowledgeSelected(f.ctx, call[0], call[1], f.scope, chosen)
		if err != nil || replayed || count != 0 || job == "" || seen[job] {
			t.Fatalf("principal=%q distinct key: job=%q count=%d replayed=%v err=%v", call[0], job, count, replayed, err)
		}
		seen[job] = true
	}
	if ackJobCount(t, f, "succeeded") != 3 || ackJobCount(t, f, "") != 3 {
		t.Fatal("each distinct key must record exactly one succeeded job and no failed one")
	}
}

// ackRecordKeys is the principal/key-hash pair of every record the test expects; keys are never stored in clear.
func ackRecordKeys() map[string]bool {
	want := map[string]bool{}
	for _, record := range [][2]string{{ackPrincipal, ackRetryKey}, {ackPrincipal, ackDistinctKey}, {ackOtherPrincipal, ackRetryKey}} {
		sum := sha256.Sum256([]byte(record[1]))
		want[record[0]+"/"+hex.EncodeToString(sum[:])] = true
	}
	return want
}

// assertAckRecordsSealed guards the encryption of the stored replays: hashed keys, 24-hour expiry and no plaintext
// job ID or response field in the ciphertext.
func assertAckRecordsSealed(t *testing.T, f ackIdemFixture, first ackOutcome) {
	t.Helper()
	want := ackRecordKeys()
	rows, err := f.pool.Query(f.ctx, `SELECT principal,key_hash,response_ciphertext FROM api_idempotency
		WHERE expires_at=created_at+interval '24 hours'`)
	if err != nil {
		t.Fatal("read idempotency records:", err)
	}
	defer rows.Close()
	got := 0
	for rows.Next() {
		var principal, keyHash string
		var sealed []byte
		if err = rows.Scan(&principal, &keyHash, &sealed); err != nil {
			t.Fatal("scan idempotency record:", err)
		}
		if !want[principal+"/"+keyHash] || bytes.Contains(sealed, []byte(first.job)) || bytes.Contains(sealed, []byte("jobId")) {
			t.Fatalf("idempotency record for %q is not a sealed, hashed-key record", principal)
		}
		got++
	}
	if err = rows.Err(); err != nil || got != len(want) {
		t.Fatalf("idempotency records: got %d want %d err=%v", got, len(want), err)
	}
	if scalar(t, f.ctx, f.pool, `SELECT count(*) FROM api_idempotency`) != len(want) {
		t.Fatal("every idempotency record must expire exactly 24 hours after it was created")
	}
}
