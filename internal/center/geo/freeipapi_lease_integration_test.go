//go:build integration

package geo

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// freeIPAPIHeldServer answers its first request only after release is called.
func freeIPAPIHeldServer(t *testing.T) (*httptest.Server, *atomic.Int32, <-chan struct{}, func()) {
	t.Helper()
	var requests atomic.Int32
	arrived, gate := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(arrived)
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
		}
		_, _ = fmt.Fprint(w, `{"ipAddress":"198.51.100.7","countryCode":"US"}`)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(release)
	return server, &requests, arrived, release
}

func TestFreeIPAPIAllowsOneRequestInFlightAcrossInstancesIntegration(t *testing.T) {
	pool, ctx := freeIPAPIBudgetPool(t)
	freeIPAPIAvoidDatabaseMidnight(t, ctx, pool)
	server, requests, arrived, release := freeIPAPIHeldServer(t)
	a, broker := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, 60, 0)
	b, _ := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, 60, 0)
	first := make(chan error, 1)
	go func() {
		_, err := a.Lookup(ctx, "198.51.100.7")
		first <- err
	}()
	<-arrived
	// Past the spacing interval, only the lease can refuse a peer.
	time.Sleep(1200 * time.Millisecond)
	var wg sync.WaitGroup
	for i := range 20 {
		provider := []Fallback{a, b}[i%2]
		wg.Go(func() {
			if _, err := provider.Lookup(ctx, "198.51.100.7"); !errors.Is(err, ErrBudgetExhausted) {
				t.Errorf("peer lookup during an in-flight request = %v", err)
			}
		})
	}
	wg.Wait()
	expectFreeIPAPICount(t, ctx, broker, requests, 1, 1)
	released := freeIPAPIDatabaseNow(t, ctx, pool)
	release()
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	completed := freeIPAPIDatabaseNow(t, ctx, pool)
	next := nextFreeIPAPIAdmission(t, ctx, pool)
	// Completion lies between the two database readings, so the spacing is exactly 1.010s from it.
	if next.Sub(released) < 1010*time.Millisecond || next.Sub(completed) > 1010*time.Millisecond {
		t.Fatalf("next admission is %v after the release and %v after the observed completion, want 1.010s from completion",
			next.Sub(released), next.Sub(completed))
	}
	if freeIPAPIAttemptBefore(t, ctx, pool, b, next) {
		// The scheduler held the peer past the spacing interval, so it is the valid second admission.
		expectFreeIPAPICount(t, ctx, broker, requests, 2, 2)
		return
	}
	freeIPAPISleepUntil(t, ctx, pool, next.Add(10*time.Millisecond))
	started := time.Now()
	expectFreeIPAPILookup(t, ctx, b, true)
	t.Logf("one admitted lookup (reserve, fresh dial, response, release) took %v", time.Since(started))
	expectFreeIPAPICount(t, ctx, broker, requests, 2, 2)
}

func TestFreeIPAPICancellationAndTimeoutReleaseTheLeaseIntegration(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cancel   bool
		failures int
	}{{"caller cancellation", true, 0}, {"provider timeout", false, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			pool, ctx := freeIPAPIBudgetPool(t)
			freeIPAPIAvoidDatabaseMidnight(t, ctx, pool)
			server, requests, arrived, _ := freeIPAPIHeldServer(t)
			provider, broker := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, 60, 0)
			core := provider.(*jsonProvider).core
			lookupCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			want := context.Canceled
			if tc.cancel {
				go func() {
					<-arrived
					cancel()
				}()
			} else {
				core.timeout, want = 2*time.Second, nil
			}
			_, err := provider.Lookup(lookupCtx, "198.51.100.7")
			if err == nil || (want != nil && !errors.Is(err, want)) {
				t.Fatalf("lookup = %v", err)
			}
			var held bool
			if err := pool.QueryRow(ctx, `SELECT lease_token IS NOT NULL FROM geo_provider_usage WHERE provider=$1`, freeIPAPIWindowKey).Scan(&held); err != nil || held {
				t.Fatalf("lease held=%v error=%v", held, err)
			}
			if gap := nextFreeIPAPIAdmission(t, ctx, pool).Sub(freeIPAPIDatabaseNow(t, ctx, pool)); gap > 1010*time.Millisecond {
				t.Fatalf("next admission is %v away, want at most the spacing interval", gap)
			}
			expectFreeIPAPICount(t, ctx, broker, requests, 1, 1)
			if core.breaker.failures != tc.failures {
				t.Fatalf("breaker failures=%d, want %d", core.breaker.failures, tc.failures)
			}
		})
	}
}

func TestFreeIPAPIKeepsTheLeaseWhenTheCooldownCannotBeStoredIntegration(t *testing.T) {
	pool, ctx := freeIPAPIBudgetPool(t)
	freeIPAPIAvoidDatabaseMidnight(t, ctx, pool)
	if _, err := pool.Exec(ctx, `CREATE OR REPLACE FUNCTION joost298_refuse_cooldown() RETURNS trigger LANGUAGE plpgsql
AS $$ BEGIN IF NEW.blocked_until IS NOT NULL THEN RAISE EXCEPTION 'cooldown refused'; END IF; RETURN NEW; END $$`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DROP FUNCTION IF EXISTS joost298_refuse_cooldown() CASCADE`)
	})
	if _, err := pool.Exec(ctx, `CREATE TRIGGER joost298_refuse_cooldown BEFORE INSERT OR UPDATE ON geo_provider_usage
FOR EACH ROW EXECUTE FUNCTION joost298_refuse_cooldown()`); err != nil {
		t.Fatal(err)
	}
	server, requests := freeIPAPIRetryAfterServer(t)
	a, broker := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, 60, 0)
	b, _ := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, 60, 0)
	if _, err := a.Lookup(ctx, "198.51.100.7"); !errors.Is(err, errCooldownNotPersisted) {
		t.Fatalf("lookup with an unstorable cooldown = %v", err)
	}
	if failures := a.(*jsonProvider).core.breaker.failures; failures != 0 {
		t.Fatalf("a local cooldown write failure counted against the provider: failures=%d", failures)
	}
	remaining := nextFreeIPAPIAdmission(t, ctx, pool).Sub(freeIPAPIDatabaseNow(t, ctx, pool))
	if remaining < 63*time.Second || remaining > 65*time.Second {
		t.Fatalf("lease holds for %v, want the advertised 65s", remaining)
	}
	// Beyond the spacing interval the unreleased lease still refuses the peer.
	time.Sleep(1200 * time.Millisecond)
	expectFreeIPAPILookup(t, ctx, b, false)
	expectFreeIPAPICount(t, ctx, broker, requests, 1, 1)
}

// freeIPAPIRetryAfterServer answers every request with 429 and only the documented Retry-After.
func freeIPAPIRetryAfterServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "65")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(server.Close)
	return server, &requests
}

func TestFreeIPAPIRetryAfterIsDurableAcrossInstancesIntegration(t *testing.T) {
	pool, ctx := freeIPAPIBudgetPool(t)
	freeIPAPIAvoidDatabaseMidnight(t, ctx, pool)
	server, requests := freeIPAPIRetryAfterServer(t)
	a, _ := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, 60, 0)
	b, broker := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, 60, 0)
	_, _ = a.Lookup(ctx, "198.51.100.7")
	remaining := freeIPAPIPersistedDeadline(t, ctx, pool).Sub(freeIPAPIDatabaseNow(t, ctx, pool))
	if remaining < 63*time.Second || remaining > 65*time.Second {
		t.Fatalf("persisted cooldown is %v away, want the advertised 65s", remaining)
	}
	// Pacing has elapsed here, so only the cooldown can refuse the peer.
	freeIPAPISleepUntil(t, ctx, pool, nextFreeIPAPIAdmission(t, ctx, pool).Add(150*time.Millisecond))
	expectFreeIPAPILookup(t, ctx, b, false)
	expectFreeIPAPICount(t, ctx, broker, requests, 1, 1)
}

// A 429 arrives at once, but both settlement writes stall past their 2s bound. The initial lease already covers
// timeout plus both bounded settlements, so no peer dispatches before the cooldown could be durable, and a lease
// that is never released still expires on its own.
func TestFreeIPAPIDelayedSettlementKeepsThePeerOutUntilTheLeaseExpiresIntegration(t *testing.T) {
	pool, ctx := freeIPAPIBudgetPool(t)
	freeIPAPIAvoidDatabaseMidnight(t, ctx, pool)
	dropFault := freeIPAPIUsageTrigger(t, ctx, pool, `IF NEW.blocked_until IS NOT NULL THEN PERFORM pg_sleep(3);
ELSIF TG_OP = 'UPDATE' THEN
	IF NEW.lease_token IS NOT NULL AND NEW.lease_token IS NOT DISTINCT FROM OLD.lease_token
		AND NEW.next_request_at IS DISTINCT FROM OLD.next_request_at THEN PERFORM pg_sleep(3); END IF;
END IF;`)
	server, requests := freeIPAPIRetryAfterServer(t)
	const timeout = time.Second
	short := func(cfg *ProviderConfig) { cfg.Timeout = timeout }
	a, broker := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, 60, 0, short)
	b, _ := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, 60, 0, short)

	started := freeIPAPIDatabaseNow(t, ctx, pool)
	result := make(chan error, 1)
	go func() {
		_, err := a.Lookup(ctx, "198.51.100.7")
		result <- err
	}()
	var finished bool
	for !finished {
		select {
		case err := <-result:
			if !errors.Is(err, errCooldownNotPersisted) {
				t.Fatalf("lookup with stalled settlements = %v", err)
			}
			finished = true
		case <-time.After(150 * time.Millisecond):
			// The settlement is stalled and the cooldown is not durable yet: the peer must not dispatch. It is
			// refused by the lease, or fails closed while waiting for the provider lock the stalled write holds.
			if _, err := b.Lookup(ctx, "198.51.100.7"); !errors.Is(err, ErrBudgetExhausted) && !errors.Is(err, errQuotaStoreUnavailable) {
				t.Fatalf("a peer was admitted while settlement was stalled: %v", err)
			}
			if sent := requests.Load(); sent != 1 {
				t.Fatalf("%d provider requests while settlement was stalled, want 1", sent)
			}
		}
	}
	settled := freeIPAPIDatabaseNow(t, ctx, pool)
	if settled.Sub(started) < 2*quotaSettleTimeout {
		t.Fatalf("settlement finished after %v, the fault did not stall both writes", settled.Sub(started))
	}
	// Neither the extension nor the cooldown was stored; the unreleased lease is the only protection left.
	var blocked bool
	if err := pool.QueryRow(ctx, `SELECT coalesce(bool_or(blocked_until IS NOT NULL), false) FROM geo_provider_usage WHERE provider=$1`, "freeipapi").Scan(&blocked); err != nil || blocked {
		t.Fatalf("cooldown stored=%v error=%v", blocked, err)
	}
	if _, err := b.Lookup(ctx, "198.51.100.7"); !errors.Is(err, ErrBudgetExhausted) {
		t.Fatalf("a peer was admitted right after the stalled settlement: %v", err)
	}
	expectFreeIPAPICount(t, ctx, broker, requests, 1, 1)

	// Crash recovery stays bounded: the lease ends at timeout plus both settlements plus the spacing.
	dropFault()
	freeIPAPISleepUntil(t, ctx, pool, nextFreeIPAPIAdmission(t, ctx, pool).Add(10*time.Millisecond))
	if bound := nextFreeIPAPIAdmission(t, ctx, pool).Sub(started); bound > timeout+2*quotaSettleTimeout+1010*time.Millisecond+time.Second {
		t.Fatalf("the unreleased lease held for %v, more than its bound", bound)
	}
	if _, err := b.Lookup(ctx, "198.51.100.7"); errors.Is(err, ErrBudgetExhausted) {
		t.Fatalf("the peer was still refused after the lease expired: %v", err)
	}
	expectFreeIPAPICount(t, ctx, broker, requests, 2, 2)
}

// The operator procedure in docs/geolocation.md is run as written against a ledger that also holds an ordinary
// cooldown and a shared allowance: only the verified column is cleared.
func TestRecoveryProcedureClearsOnlyTheVerifiedStuckValueIntegration(t *testing.T) {
	pool, ctx := freeIPAPIBudgetPool(t)
	text, err := os.ReadFile("../../../docs/geolocation.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(text), "### Recovering a stuck FreeIPAPI block")
	if !found {
		t.Fatal("recovery procedure heading is missing")
	}
	var statements []string
	for _, block := range strings.Split(section, "```sql\n")[1:] {
		statement, _, closed := strings.Cut(block, "```")
		if !closed {
			t.Fatal("recovery procedure SQL block is not closed")
		}
		statements = append(statements, statement)
	}
	if len(statements) != 3 {
		t.Fatalf("found %d SQL blocks in the recovery procedure, want 3", len(statements))
	}
	snapshot := func() map[string]string {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT provider || ' ' || day::text,
	coalesce(blocked_until::text,'-') || '|' || coalesce(next_request_at::text,'-') || '|' || coalesce(lease_token,'-') || '|' || coalesce(minute_allowance::text,'-')
FROM geo_provider_usage`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		all := map[string]string{}
		for rows.Next() {
			var key, value string
			if err := rows.Scan(&key, &value); err != nil {
				t.Fatal(err)
			}
			all[key] = value
		}
		return all
	}
	run := func(sql string, values map[string]string) {
		t.Helper()
		for key, value := range values {
			sql = strings.ReplaceAll(sql, key, value)
		}
		var kept []string
		for _, line := range strings.Split(sql, "\n") {
			if !strings.HasPrefix(strings.TrimSpace(line), "--") {
				kept = append(kept, line)
			}
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		body := strings.TrimSpace(strings.Join(kept, "\n"))
		body = strings.TrimSuffix(strings.TrimPrefix(body, "BEGIN;"), "COMMIT;")
		tag, err := tx.Exec(ctx, body)
		if err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("recovery statement = (%v, %v), want UPDATE 1", tag, err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name      string
		statement int
		values    map[string]string
		row       string
		cleared   string
	}{
		{"cooldown", 1, map[string]string{"<day>": "2026-12-26", "<blocked_until>": "2300-01-01 00:00:00+00"},
			"freeipapi 2026-12-26", "-|-|-|-"},
		{"slot", 2, map[string]string{"<day>": "0001-01-01", "<next_request_at>": "2300-01-01 00:00:00+00", "<lease_token>": "stuck"},
			"freeipapi-window 0001-01-01", "-|-|-|30"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := pool.Exec(ctx, `TRUNCATE geo_provider_usage`); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `INSERT INTO geo_provider_usage(provider, day, blocked_until, next_request_at, lease_token, minute_allowance) VALUES
('freeipapi', '2026-12-26', '2300-01-01 00:00:00+00', NULL, NULL, NULL),
('freeipapi', '2026-12-27', '2026-12-27 10:00:30+00', NULL, NULL, NULL),
('freeipapi-window', '0001-01-01', NULL, '2300-01-01 00:00:00+00', 'stuck', 30)`); err != nil {
				t.Fatal(err)
			}
			before := snapshot()
			run(statements[tc.statement], tc.values)
			after := snapshot()
			if len(after) != len(before) {
				t.Fatalf("rows before=%d after=%d", len(before), len(after))
			}
			for key, value := range before {
				want := value
				if key == tc.row {
					want = tc.cleared
				}
				if after[key] != want {
					t.Errorf("row %q = %q, want %q", key, after[key], want)
				}
			}
		})
	}
}

// With both values stuck on separate rows, step 4 runs twice. The comparison baseline of the second transaction is
// the step 2 output re-read after the first COMMIT, not the original output, which no longer describes the ledger.
// The documented sequence is checked in order, then executed as written against the real ledger.
func TestRecoveryProcedureRebasesTheComparisonAfterEachCommitIntegration(t *testing.T) {
	pool, ctx := freeIPAPIBudgetPool(t)
	text, err := os.ReadFile("../../../docs/geolocation.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(text), "### Recovering a stuck FreeIPAPI block")
	if !found {
		t.Fatal("recovery procedure heading is missing")
	}
	_, afterStep4, found := strings.Cut(section, "\n4. ")
	if !found {
		t.Fatal("recovery procedure step 4 is missing")
	}
	step4, _, found := strings.Cut(afterStep4, "For a stuck cooldown")
	if !found {
		t.Fatal("recovery procedure step 4 is not followed by its cooldown statement")
	}
	step4 = strings.Join(strings.Fields(step4), " ")
	if strings.Contains(step4, "must equal the step 2 output") {
		t.Error("step 4 still compares the second transaction with the original step 2 output")
	}
	cursor := 0
	for _, phrase := range []string{
		"the baseline of the first transaction is the step 2 output",
		"After each `COMMIT`, run the step 2 `SELECT` again",
		"use that fresh output as the baseline of the next transaction",
		"Keep the original step 2 output unchanged for the audit record",
	} {
		at := strings.Index(step4[cursor:], phrase)
		if at < 0 {
			t.Fatalf("step 4 lacks %q in this order", phrase)
		}
		cursor += at + len(phrase)
	}

	var statements []string
	for _, block := range strings.Split(section, "```sql\n")[1:] {
		statement, _, closed := strings.Cut(block, "```")
		if !closed {
			t.Fatal("recovery procedure SQL block is not closed")
		}
		statements = append(statements, statement)
	}
	if len(statements) != 3 {
		t.Fatalf("found %d SQL blocks in the recovery procedure, want 3", len(statements))
	}
	type output [][]string
	// read runs the documented step 2 SELECT and returns its rows as text.
	read := func(db interface {
		Query(context.Context, string, ...any) (pgx.Rows, error)
	}) output {
		t.Helper()
		rows, err := db.Query(ctx, statements[0])
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var all output
		for rows.Next() {
			values, err := rows.Values()
			if err != nil {
				t.Fatal(err)
			}
			row := make([]string, len(values))
			for i, value := range values {
				row[i] = fmt.Sprint(value)
			}
			all = append(all, row)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return all
	}
	columns := []string{"provider", "day", "blocked_until", "next_request_at", "lease_token", "minute_allowance"}
	// differences lists "provider day column" for every cell that differs between two outputs.
	differences := func(baseline, current output) []string {
		t.Helper()
		if len(baseline) != len(current) {
			t.Fatalf("step 2 output had %d rows, now %d", len(baseline), len(current))
		}
		var changed []string
		for i := range baseline {
			for c := 2; c < len(columns); c++ {
				if baseline[i][c] != current[i][c] {
					changed = append(changed, baseline[i][0]+" "+baseline[i][1][:10]+" "+columns[c])
				}
			}
		}
		return changed
	}
	run := func(sql string, values map[string]string, baseline output, want []string) {
		t.Helper()
		for key, value := range values {
			sql = strings.ReplaceAll(sql, key, value)
		}
		var kept []string
		for _, line := range strings.Split(sql, "\n") {
			if !strings.HasPrefix(strings.TrimSpace(line), "--") {
				kept = append(kept, line)
			}
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		body := strings.TrimSpace(strings.Join(kept, "\n"))
		body = strings.TrimSuffix(strings.TrimPrefix(body, "BEGIN;"), "COMMIT;")
		if tag, err := tx.Exec(ctx, body); err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("recovery statement = (%v, %v), want UPDATE 1", tag, err)
		}
		if got := differences(baseline, read(tx)); !slices.Equal(got, want) {
			t.Fatalf("before COMMIT the step 2 output differs from its baseline in %q, want only %q", got, want)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := pool.Exec(ctx, `INSERT INTO geo_provider_usage(provider, day, blocked_until, next_request_at, lease_token, minute_allowance) VALUES
('freeipapi', '2026-12-26', '2300-01-01 00:00:00+00', NULL, NULL, NULL),
('freeipapi', '2026-12-27', '2026-12-27 10:00:30+00', NULL, NULL, NULL),
('freeipapi-window', '0001-01-01', NULL, '2300-01-01 00:00:00+00', 'stuck', 30)`); err != nil {
		t.Fatal(err)
	}
	original := read(pool) // kept unchanged for the audit record
	run(statements[1], map[string]string{"<day>": "2026-12-26", "<blocked_until>": "2300-01-01 00:00:00+00"},
		original, []string{"freeipapi 2026-12-26 blocked_until"})
	// Step 4 again: the fresh output is the baseline of the second transaction.
	fresh := read(pool)
	run(statements[2], map[string]string{"<day>": "0001-01-01", "<next_request_at>": "2300-01-01 00:00:00+00", "<lease_token>": "stuck"},
		fresh, []string{"freeipapi-window 0001-01-01 next_request_at", "freeipapi-window 0001-01-01 lease_token"})
	// Against the original output the second transaction would also show the first, already committed change:
	// the stale baseline is what made a correct state look like a reason to roll back.
	final := read(pool)
	if got := differences(original, final); !slices.Equal(got, []string{"freeipapi 2026-12-26 blocked_until",
		"freeipapi-window 0001-01-01 next_request_at", "freeipapi-window 0001-01-01 lease_token"}) {
		t.Fatalf("final state differs from the original in %q", got)
	}
	if got := differences(fresh, final); len(got) != 2 {
		t.Fatalf("final state differs from the fresh baseline in %q, want only the slot columns", got)
	}
	// The ordinary cooldown and the shared allowance never changed.
	for _, row := range final {
		switch {
		case row[0] == "freeipapi" && row[1][:10] == "2026-12-27" && row[2] != original[1][2]:
			t.Errorf("ordinary cooldown changed to %s", row[2])
		case row[0] == "freeipapi-window" && row[5] != "30":
			t.Errorf("shared allowance changed to %s", row[5])
		}
	}
}
