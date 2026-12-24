//go:build integration

package alerts_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jooservices/speedtest/internal/shared/testenv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
	"github.com/jooservices/speedtest/internal/center/agentapi"
	"github.com/jooservices/speedtest/internal/center/alerts"
	"github.com/jooservices/speedtest/internal/center/db"
	"github.com/jooservices/speedtest/internal/center/db/dbtest"
	"github.com/jooservices/speedtest/internal/center/geo"
	"github.com/jooservices/speedtest/internal/center/ipwatch"
	"github.com/jooservices/speedtest/internal/center/notify"
	"github.com/jooservices/speedtest/internal/center/settings"
	"github.com/jooservices/speedtest/internal/shared/config"
	"github.com/jooservices/speedtest/internal/shared/failureclass"
)

const (
	testNodeID = "10000000-0000-4000-8000-000000000001"
	appKey     = "0123456789abcdef0123456789abcdef" // gitleaks:allow (fixed test-only key)
)

func openIntegrationDB(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	path, err := filepath.Abs("../../../.env")
	if err != nil {
		t.Fatal("worktree environment path is invalid")
	}
	values, err := godotenv.Read(path)
	if err != nil {
		t.Fatal("worktree .env is required")
	}
	testenv.Apply(t, values)
	cfg, err := config.LoadCenter()
	if err != nil || db.CheckDestructiveAllowed(cfg.AppEnv) != nil {
		t.Fatal("integration tests require a configured worktree test database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	t.Cleanup(cancel)
	pool, err := db.Open(ctx, cfg.Database)
	if err != nil {
		t.Fatal("cannot connect to the configured worktree database")
	}
	t.Cleanup(pool.Close)
	t.Log("PASS: worktree test database identity and ownership marker verified")
	return pool, ctx
}

func integrationDB(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	pool, ctx := openIntegrationDB(t)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	return pool, ctx
}

func TestWorktreeDatabaseIdentityIntegration(t *testing.T) {
	openIntegrationDB(t)
}

func addNode(t *testing.T, ctx context.Context, pool *pgxpool.Pool, id, name string, created time.Time, interval int) {
	t.Helper()
	if _, err := pool.Exec(ctx, `INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps,created_at)
		VALUES ($1,$2,100,50,$3)`, id, name, created); err != nil {
		t.Fatal("create integration node")
	}
	if _, err := pool.Exec(ctx, `WITH legacy AS (INSERT INTO schedules(node_id,interval_minutes,offset_minutes,enabled) VALUES ($1,$2,0,true) RETURNING *) INSERT INTO engine_schedules SELECT node_id,'ookla',interval_minutes,offset_minutes,enabled,revision FROM legacy`, id, interval); err != nil {
		t.Fatal("create integration schedule")
	}
}

func addRule(t *testing.T, ctx context.Context, store *alerts.Store, key string, in alerts.RuleInput) string {
	t.Helper()
	data, replay, err := store.CreateRule(ctx, "owner:alerts-test", key, in)
	if err != nil || replay {
		t.Fatalf("create alert rule: replay=%t err=%v", replay, err)
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &created); err != nil || created.ID == "" {
		t.Fatal("alert create response did not contain an ID")
	}
	return created.ID
}

type integrationNotificationPreferences struct {
	view    settings.Settings
	secrets map[string]string
}

func (p integrationNotificationPreferences) NotificationConfig(_ context.Context, _ pgx.Tx, channel string) (settings.Settings, string, error) {
	return p.view, p.secrets[channel], nil
}

type integrationNotificationSender func(context.Context, string, string, string, string) error

func (s integrationNotificationSender) Send(ctx context.Context, channel, to, secret, message string) error {
	return s(ctx, channel, to, secret, message)
}

func integrationAlertStores(t *testing.T, pool *pgxpool.Pool, configured []string, sender notify.Sender) (*alerts.Store, *notify.Store) {
	t.Helper()
	view := settings.Settings{CenterURL: "https://speedtest.example.test", NotifyQuietCritical: true}
	secrets := make(map[string]string, len(configured))
	for _, channel := range configured {
		switch channel {
		case "email":
			view.Notify.Email = settings.ChannelConfig{On: true, To: "owner@example.test"}
		case "telegram":
			view.Notify.Telegram = settings.ChannelConfig{On: true, To: "10001"}
			secrets[channel] = "test-bot-token"
		case "slack":
			view.Notify.Slack = settings.ChannelConfig{On: true}
			secrets[channel] = "https://example.test/slack"
		case "webhook":
			view.Notify.Webhook = settings.ChannelConfig{On: true}
			secrets[channel] = "https://example.test/webhook"
		default:
			t.Fatalf("unknown integration notification channel %q", channel)
		}
	}
	notifications := &notify.Store{
		DB: pool, Settings: integrationNotificationPreferences{view: view, secrets: secrets}, Sender: sender,
	}
	alertsStore := &alerts.Store{
		DB: pool, AppKey: []byte(appKey), ChannelReadiness: notifications,
	}
	return alertsStore, notifications
}

func integrationAlertStore(t *testing.T, pool *pgxpool.Pool) *alerts.Store {
	store, _ := integrationAlertStores(t, pool, []string{"email", "telegram", "slack", "webhook"}, nil)
	return store
}

type ackFixtureEvent struct {
	id      string
	ts      time.Time
	ongoing bool
	acked   bool
}

// insertAckFixture stores synthetic events for one node in a single statement; resolved events end a minute after ts.
func insertAckFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, nodeID string, events []ackFixtureEvent) {
	t.Helper()
	ids := make([]string, len(events))
	stamps := make([]time.Time, len(events))
	ongoing := make([]bool, len(events))
	acked := make([]bool, len(events))
	for i, e := range events {
		ids[i], stamps[i], ongoing[i], acked[i] = e.id, e.ts, e.ongoing, e.acked
	}
	if _, err := pool.Exec(ctx, `INSERT INTO alert_events(id,node_id,severity,ts,resolved_at,title,acked)
		SELECT f.id,$1::uuid,'warn',f.ts,CASE WHEN f.ongoing THEN NULL ELSE f.ts+interval '1 minute' END,'JOOST-225 fixture',f.acked
		FROM unnest($2::uuid[],$3::timestamptz[],$4::boolean[],$5::boolean[]) AS f(id,ts,ongoing,acked)`, nodeID, ids, stamps, ongoing, acked); err != nil {
		t.Fatalf("insert alert activity fixture: %v", err)
	}
}

// fixtureIDs returns the IDs whose state matches the API Ongoing and Unacked values, preserving the events order.
func fixtureIDs(events []ackFixtureEvent, ongoing, unacked string) []string {
	ids := make([]string, 0, len(events))
	for _, e := range events {
		if (ongoing == "" || fmt.Sprint(e.ongoing) == ongoing) && (unacked == "" || fmt.Sprint(!e.acked) == unacked) {
			ids = append(ids, e.id)
		}
	}
	return ids
}

func alertEventIDs(events []alerts.Event) []string {
	ids := make([]string, len(events))
	for i, e := range events {
		ids[i] = e.ID
	}
	return ids
}

func ackedEventIDs(t *testing.T, ctx context.Context, pool *pgxpool.Pool, nodeID string) []string {
	t.Helper()
	var ids []string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(array_agg(id::text ORDER BY id),ARRAY[]::text[]) FROM alert_events WHERE node_id=$1 AND acked`, nodeID).Scan(&ids); err != nil {
		t.Fatalf("read acknowledged fixture events: %v", err)
	}
	return ids
}

// TestActivityCursorPagingIntegration: acknowledging or resolving an event already shown must not hide a later one.
// Each later page continues after the last event shown, so changes before the cursor cannot shift it.
func TestActivityCursorPagingIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	store := integrationAlertStore(t, pool)
	const nodeID = "22510000-0000-4000-8000-000000000000"
	asOf := time.Date(2026, time.January, 15, 12, 0, 0, 0, time.UTC)
	addNode(t, ctx, pool, nodeID, "JOOST-225 cursor fixture", asOf.AddDate(-1, 0, 0), 60)
	fixture := make([]ackFixtureEvent, 30)
	for i := range fixture {
		// Two events share each ts, so the cursor also has to break ties by ID.
		fixture[i] = ackFixtureEvent{id: fmt.Sprintf("22510000-0000-4000-8000-%012d", i+1), ts: asOf.Add(-time.Duration(i/2) * time.Minute), ongoing: true}
	}
	insertAckFixture(t, ctx, pool, nodeID, fixture)
	sort.Slice(fixture, func(i, j int) bool {
		if !fixture[i].ts.Equal(fixture[j].ts) {
			return fixture[i].ts.After(fixture[j].ts)
		}
		return fixture[i].id > fixture[j].id
	})
	want := fixtureIDs(fixture, "", "")
	for _, tc := range []struct {
		name, change string
		filter       alerts.EventFilter
	}{
		{"acknowledged", `UPDATE alert_events SET acked=true WHERE id=$1`, alerts.EventFilter{State: "all", NodeID: nodeID, Unacked: "true"}},
		{"resolved", `UPDATE alert_events SET resolved_at=ts WHERE id=$1`, alerts.EventFilter{State: "all", NodeID: nodeID, Ongoing: "true"}},
	} {
		if got := cursorPages(t, ctx, pool, store, tc.filter, tc.change); !slices.Equal(got, want) {
			t.Fatalf("%s mid-paging:\n got=%v\nwant=%v", tc.name, got, want)
		}
	}
}

// cursorPages reads three pages of ten, applies change to the third event of page 1 after reading it, and continues
// each later page after the last event shown.
func cursorPages(t *testing.T, ctx context.Context, pool *pgxpool.Pool, store *alerts.Store, filter alerts.EventFilter, change string) []string {
	t.Helper()
	const size = 10
	var got []string
	var events []alerts.Event
	for page := 1; page <= 3; page++ {
		if page > 1 {
			last := events[len(events)-1]
			at, err := time.Parse(time.RFC3339Nano, last.TS)
			if err != nil {
				t.Fatal("parse cursor timestamp:", err)
			}
			filter.CursorTS, filter.CursorID = at, last.ID
		}
		listed, total, err := store.ListEvents(ctx, filter, page, size)
		if err != nil || total != 3*size || len(listed) != size {
			t.Fatalf("page %d: total=%d rows=%d err=%v", page, total, len(listed), err)
		}
		events = listed
		got = append(got, alertEventIDs(events)...)
		if page == 1 {
			if _, err = pool.Exec(ctx, change, events[2].ID); err != nil {
				t.Fatal("change a shown event:", err)
			}
		}
	}
	return got
}

func TestAlertActivityPagingFiltersAndSelectiveAcknowledgementIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	store := integrationAlertStore(t, pool)
	const nodeID = "22500000-0000-4000-9000-000000000001"
	const oldID = "22500000-0000-4000-8000-000000000121"
	asOf := time.Date(2026, time.January, 15, 12, 0, 0, 0, time.UTC)
	addNode(t, ctx, pool, nodeID, "JOOST-225 activity fixture", asOf.AddDate(-3, 0, 0), 60)
	fixture := make([]ackFixtureEvent, 0, 121)
	for i := 0; i < 120; i++ {
		// Three events share each ts, and each of the four ongoing/unacked state pairs gets 30 events.
		fixture = append(fixture, ackFixtureEvent{id: fmt.Sprintf("22500000-0000-4000-8000-%012d", i+1),
			ts: asOf.Add(-time.Duration(i/3) * time.Minute), ongoing: i%4 < 2, acked: i%2 == 1})
	}
	// An acknowledged incident still ongoing from long before any historical activity window.
	fixture = append(fixture, ackFixtureEvent{id: oldID, ts: asOf.AddDate(-2, 0, 0), ongoing: true, acked: true})
	insertAckFixture(t, ctx, pool, nodeID, fixture)
	sort.Slice(fixture, func(i, j int) bool {
		if !fixture[i].ts.Equal(fixture[j].ts) {
			return fixture[i].ts.After(fixture[j].ts)
		}
		return fixture[i].id > fixture[j].id
	})
	want := fixtureIDs(fixture, "", "")
	// An event that arrives mid-paging must not shift the AsOf-pinned pages.
	late := ackFixtureEvent{id: "22500000-0000-4000-8000-000000000900", ts: asOf.Add(time.Minute), ongoing: true}
	f := activityAckFixture{ctx: ctx, pool: pool, store: store, asOf: asOf, fixture: fixture, nodeID: nodeID, oldID: oldID, late: late}
	assertPinnedActivityPages(t, f, want)
	assertActivityFilterCounts(t, f)

	scope := alerts.EventFilter{State: "all", NodeID: nodeID, AsOf: asOf, Ongoing: "true"}
	before := ackedEventIDs(t, ctx, pool, nodeID)
	previewed := previewScopedAcknowledge(t, f, scope, before)
	assertFailedConfirmationsAckNothing(t, f, scope, previewed, before)
	stale, jobID, changed, wantAcked := confirmStalePreview(t, f, scope, previewed, before)
	assertConfirmationReplays(t, f, scope, stale, jobID, changed)
	assertRepeatedConfirmationNoop(t, f, scope, previewed, jobID, wantAcked)

	// JOOST-225: with the center clock at asOf, late is stamped ahead of it. Activity lists it (no ts bound), so a
	// fresh preview without AsOf must include it, while a scope pinned to asOf must keep excluding it.
	clocked := *store
	clocked.Now = func() time.Time { return asOf }
	f.store = &clocked
	listed := listUnackedAheadOfClock(t, f)
	freshIDs, freshAsOf := previewFreshAcknowledge(t, f, listed)
	assertPinnedScopeExcludesLate(t, f, len(listed))
	confirmFreshSelection(t, f, freshIDs, freshAsOf, wantAcked)
}

// activityAckFixture carries the activity fixture shared by the focused selective acknowledgement checks.
type activityAckFixture struct {
	ctx     context.Context
	pool    *pgxpool.Pool
	store   *alerts.Store
	asOf    time.Time
	fixture []ackFixtureEvent
	nodeID  string
	oldID   string
	late    ackFixtureEvent
}

// assertPinnedActivityPages checks that an event arriving mid-paging does not shift the AsOf-pinned pages.
func assertPinnedActivityPages(t *testing.T, f activityAckFixture, want []string) {
	t.Helper()
	const size = 10
	got := make([]string, 0, len(want))
	for page := 1; page <= (len(want)+size-1)/size+1; page++ {
		events, total, err := f.store.ListEvents(f.ctx, alerts.EventFilter{State: "all", NodeID: f.nodeID, AsOf: f.asOf}, page, size)
		if err != nil || total != len(want) {
			t.Fatalf("activity page %d: total=%d err=%v", page, total, err)
		}
		got = append(got, alertEventIDs(events)...)
		if page == 1 {
			insertAckFixture(t, f.ctx, f.pool, f.nodeID, []ackFixtureEvent{f.late})
		}
	}
	if len(want) != 121 || !slices.Equal(got, want) || got[len(got)-1] != f.oldID {
		t.Fatalf("pinned activity pages are not stable:\n got=%v\nwant=%v", got, want)
	}
}

// assertActivityFilterCounts checks every ongoing/unacked filter combination against the fixture.
func assertActivityFilterCounts(t *testing.T, f activityAckFixture) {
	t.Helper()
	for _, tc := range []struct {
		ongoing, unacked string
		count            int
	}{{"true", "true", 30}, {"true", "false", 31}, {"false", "true", 30}, {"false", "false", 30}, {"true", "", 61}, {"", "true", 60}} {
		expected := fixtureIDs(f.fixture, tc.ongoing, tc.unacked)
		events, total, err := f.store.ListEvents(f.ctx, alerts.EventFilter{State: "all", NodeID: f.nodeID, AsOf: f.asOf, Ongoing: tc.ongoing, Unacked: tc.unacked}, 1, 100)
		if err != nil || total != tc.count || len(expected) != tc.count || !slices.Equal(alertEventIDs(events), expected) {
			t.Fatalf("ongoing=%q unacked=%q: total=%d want=%d events=%d err=%v", tc.ongoing, tc.unacked, total, tc.count, len(events), err)
		}
	}
}

// previewScopedAcknowledge previews the ongoing scope, checks it acknowledges nothing and returns the previewed IDs.
func previewScopedAcknowledge(t *testing.T, f activityAckFixture, scope alerts.EventFilter, before []string) []string {
	t.Helper()
	scoped := fixtureIDs(f.fixture, "true", "true")
	preview, err := f.store.PreviewAcknowledge(f.ctx, scope)
	if err != nil || preview.Total != len(scoped) || preview.Truncated || preview.AsOf != f.asOf.Format(time.RFC3339Nano) || !slices.Equal(preview.IDs, scoped) {
		t.Fatalf("scoped preview: %+v err=%v", preview, err)
	}
	if !slices.Equal(ackedEventIDs(t, f.ctx, f.pool, f.nodeID), before) {
		t.Fatal("a preview must not acknowledge anything")
	}
	return preview.IDs
}

// assertFailedConfirmationsAckNothing checks cancelled and duplicate-ID confirmations fail without acknowledging.
func assertFailedConfirmationsAckNothing(t *testing.T, f activityAckFixture, scope alerts.EventFilter, previewed, before []string) {
	t.Helper()
	cancelled, cancel := context.WithCancel(f.ctx)
	cancel()
	if _, _, _, err := f.store.AcknowledgeSelected(cancelled, ackPrincipal, "synthetic-activity-cancelled", scope, previewed); err == nil {
		t.Fatal("a cancelled confirmation must fail")
	}
	if _, _, _, err := f.store.AcknowledgeSelected(f.ctx, ackPrincipal, "synthetic-activity-duplicate", scope, append(slices.Clone(previewed), previewed[0])); !errors.Is(err, alerts.ErrInvalid) {
		t.Fatalf("duplicate confirmation IDs error = %v", err)
	}
	if !slices.Equal(ackedEventIDs(t, f.ctx, f.pool, f.nodeID), before) {
		t.Fatal("a failed confirmation must not acknowledge anything")
	}
}

// acknowledgePreviewedEvent acknowledges one previewed event individually so the preview goes stale.
func acknowledgePreviewedEvent(t *testing.T, f activityAckFixture, id string) {
	t.Helper()
	first, etag, err := f.store.GetEvent(f.ctx, id)
	if err != nil {
		t.Fatal("read previewed event:", err)
	}
	if _, _, err = f.store.Acknowledge(f.ctx, first.ID, true, etag); err != nil {
		t.Fatal("acknowledge previewed event:", err)
	}
}

// confirmStalePreview confirms a stale preview that also names events outside its scope and returns the confirmed
// IDs, the recorded job outcome and the expected acknowledged IDs.
func confirmStalePreview(t *testing.T, f activityAckFixture, scope alerts.EventFilter, previewed, before []string) ([]string, string, int, []string) {
	t.Helper()
	// The preview goes stale: one previewed event is acknowledged individually, and the confirmation also names a
	// resolved event and the late event, both outside the previewed scope.
	acknowledgePreviewedEvent(t, f, previewed[0])
	outside := fixtureIDs(f.fixture, "false", "true")[0]
	stale := append(slices.Clone(previewed), outside, f.late.id)
	jobID, changed, replayed, err := f.store.AcknowledgeSelected(f.ctx, ackPrincipal, "synthetic-activity-stale", scope, stale)
	if err != nil || replayed || jobID == "" || changed != len(previewed)-1 {
		t.Fatalf("stale confirmation: job=%q changed=%d replayed=%v err=%v", jobID, changed, replayed, err)
	}
	wantAcked := append(slices.Clone(before), previewed...)
	slices.Sort(wantAcked)
	if got := ackedEventIDs(t, f.ctx, f.pool, f.nodeID); !slices.Equal(got, wantAcked) {
		t.Fatalf("stale confirmation changed events outside its scope:\n got=%v\nwant=%v", got, wantAcked)
	}
	if scalar(t, f.ctx, f.pool, `SELECT count(*) FROM maintenance_jobs WHERE id=$1 AND status='succeeded' AND kind='alerts-acknowledge-selected'`, jobID) != 1 {
		t.Fatal("the selective acknowledgement must be recorded as a succeeded job")
	}
	return stale, jobID, changed, wantAcked
}

// assertConfirmationReplays checks retrying a confirmation with the same key replays the recorded job.
func assertConfirmationReplays(t *testing.T, f activityAckFixture, scope alerts.EventFilter, stale []string, jobID string, changed int) {
	t.Helper()
	if replay, count, replayed, err := f.store.AcknowledgeSelected(f.ctx, ackPrincipal, "synthetic-activity-stale", scope, stale); err != nil || !replayed || replay != jobID || count != changed {
		t.Fatalf("retrying a confirmation must replay it: job=%q changed=%d replayed=%v err=%v", replay, count, replayed, err)
	}
}

// assertRepeatedConfirmationNoop checks repeating a confirmation under a new key changes nothing.
func assertRepeatedConfirmationNoop(t *testing.T, f activityAckFixture, scope alerts.EventFilter, previewed []string, jobID string, wantAcked []string) {
	t.Helper()
	if again, changed, replayed, err := f.store.AcknowledgeSelected(f.ctx, ackPrincipal, "synthetic-activity-repeat", scope, previewed); err != nil || replayed || again == jobID || changed != 0 {
		t.Fatalf("repeating a confirmation must change nothing: job=%q changed=%d replayed=%v err=%v", again, changed, replayed, err)
	}
	if !slices.Equal(ackedEventIDs(t, f.ctx, f.pool, f.nodeID), wantAcked) {
		t.Fatal("repeating a confirmation must not acknowledge anything else")
	}
}

// listUnackedAheadOfClock checks activity lists the late event ahead of the center clock first and returns the rows.
func listUnackedAheadOfClock(t *testing.T, f activityAckFixture) []alerts.Event {
	t.Helper()
	listed, listedTotal, err := f.store.ListEvents(f.ctx, alerts.EventFilter{State: "all", NodeID: f.nodeID, Unacked: "true"}, 1, 100)
	if err != nil || listedTotal != 31 || len(listed) != 31 || listed[0].ID != f.late.id {
		t.Fatalf("unacknowledged activity: total=%d rows=%d err=%v", listedTotal, len(listed), err)
	}
	return listed
}

// previewFreshAcknowledge checks a preview without AsOf covers the late event and returns its IDs and AsOf.
func previewFreshAcknowledge(t *testing.T, f activityAckFixture, listed []alerts.Event) ([]string, string) {
	t.Helper()
	fresh, err := f.store.PreviewAcknowledge(f.ctx, alerts.EventFilter{State: "all", NodeID: f.nodeID})
	if err != nil || fresh.Total != len(listed) || len(fresh.IDs) < 2 || !slices.Equal(fresh.IDs, alertEventIDs(listed)[:len(fresh.IDs)]) ||
		fresh.AsOf != f.late.ts.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("fresh preview must cover the event ahead of the center clock: %+v err=%v", fresh, err)
	}
	return fresh.IDs, fresh.AsOf
}

// assertPinnedScopeExcludesLate checks a scope pinned to asOf neither previews nor acknowledges the late event.
func assertPinnedScopeExcludesLate(t *testing.T, f activityAckFixture, listedTotal int) {
	t.Helper()
	pinnedScope := alerts.EventFilter{State: "all", NodeID: f.nodeID, AsOf: f.asOf}
	pinned, err := f.store.PreviewAcknowledge(f.ctx, pinnedScope)
	if err != nil || pinned.Total != listedTotal-1 || pinned.AsOf != f.asOf.Format(time.RFC3339Nano) || slices.Contains(pinned.IDs, f.late.id) {
		t.Fatalf("pinned preview must keep its asOf: %+v err=%v", pinned, err)
	}
	if _, changed, _, err := f.store.AcknowledgeSelected(f.ctx, ackPrincipal, "synthetic-activity-pinned", pinnedScope, []string{f.late.id}); err != nil || changed != 0 {
		t.Fatalf("pinned confirmation acknowledged an event after its asOf: changed=%d err=%v", changed, err)
	}
}

// confirmFreshSelection confirms a user selection within the fresh preview and checks only it was acknowledged.
func confirmFreshSelection(t *testing.T, f activityAckFixture, freshIDs []string, freshAsOfText string, wantAcked []string) {
	t.Helper()
	freshAsOf, err := time.Parse(time.RFC3339Nano, freshAsOfText)
	if err != nil {
		t.Fatal("parse fresh preview asOf:", err)
	}
	chosen := []string{f.late.id, freshIDs[1]}
	if _, changed, _, err := f.store.AcknowledgeSelected(f.ctx, ackPrincipal, "synthetic-activity-fresh", alerts.EventFilter{State: "all", NodeID: f.nodeID, AsOf: freshAsOf}, chosen); err != nil || changed != len(chosen) {
		t.Fatalf("fresh confirmation: changed=%d err=%v", changed, err)
	}
	wantAcked = append(slices.Clone(wantAcked), chosen...)
	slices.Sort(wantAcked)
	if got := ackedEventIDs(t, f.ctx, f.pool, f.nodeID); !slices.Equal(got, wantAcked) {
		t.Fatalf("confirmation acknowledged events the user did not select:\n got=%v\nwant=%v", got, wantAcked)
	}
}

type allIntegrationChannelsReady struct{}

func (allIntegrationChannelsReady) ConfiguredChannels(_ context.Context, _ pgx.Tx, channels []string) ([]string, error) {
	return channels, nil
}

func scalar(t *testing.T, ctx context.Context, pool *pgxpool.Pool, query string, args ...any) int {
	t.Helper()
	var count int
	if err := pool.QueryRow(ctx, query, args...).Scan(&count); err != nil {
		t.Fatal("count alert rows")
	}
	return count
}

func saveAlertResult(t *testing.T, ctx context.Context, agent *agentapi.Postgres, result agentapi.Result) {
	t.Helper()
	if duplicate, err := agent.SaveResult(ctx, testNodeID, result); err != nil || duplicate {
		t.Fatalf("save alert fixture %s status=%s class=%s: duplicate=%t err=%v", result.ID, result.Status, result.FailureClass, duplicate, err)
	}
}

func assertAlertActive(t *testing.T, ctx context.Context, pool *pgxpool.Pool, ruleID string) {
	t.Helper()
	if scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE rule_id=$1 AND resolved_at IS NULL`, ruleID) != 1 {
		t.Fatalf("expected one unresolved alert for rule %s", ruleID)
	}
}

func TestRateLimitedResultsPreserveMeasurementAlertStateIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	addNode(t, ctx, pool, testNodeID, "alert-rate-limit", time.Now().UTC().Add(-time.Hour), 30)
	store := integrationAlertStore(t, pool)
	failRule := addRule(t, ctx, store, "rate-fail", alerts.RuleInput{Name: "Failures", Metric: "failed", Op: ">=", Value: 1, ForTests: 2, AllNodes: true, Severity: "warn", Channels: []string{"email"}, Enabled: true})
	pingRule := addRule(t, ctx, store, "rate-ping", alerts.RuleInput{Name: "High ping", Metric: "ping", Op: ">", Value: 50, ForTests: 2, AllNodes: true, Severity: "warn", Channels: []string{"email"}, Enabled: true})
	agent := &agentapi.Postgres{Pool: pool, Hook: store}
	base := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)
	ip := "203.0.113.81"
	for index, class := range []string{"ping", "rate_limited", "ping", "rate_limited"} {
		item := testResult(fmt.Sprintf("73000000-0000-4000-8000-%012x", index+1), base.Add(time.Duration(index)*time.Minute), map[string]string{"ping": "ok", "rate_limited": "failed"}[class], nil, 0)
		item.Engine = "ookla"
		if class == "ping" {
			item = testResult(fmt.Sprintf("73000000-0000-4000-8000-%012x", index+1), base.Add(time.Duration(index)*time.Minute), "ok", &ip, 100)
			*item.Ping = 100
		} else {
			item.FailureClass = "rate_limited"
		}
		saveAlertResult(t, ctx, agent, item)
	}
	assertAlertActive(t, ctx, pool, pingRule)
	for index, class := range []string{"failed", "rate_limited", "failed", "rate_limited"} {
		status := class
		if class == "rate_limited" {
			status = "failed"
		}
		item := testResult(fmt.Sprintf("73000000-0000-4000-8000-%012x", index+5), base.Add(time.Duration(index+4)*time.Minute), status, nil, 0)
		item.Engine = "ookla"
		if class == "rate_limited" {
			item.FailureClass = "rate_limited"
		} else {
			item.FailureClass = "timeout"
		}
		saveAlertResult(t, ctx, agent, item)
	}
	assertAlertActive(t, ctx, pool, failRule)
	var failurePayload map[string]string
	if err := pool.QueryRow(ctx, `SELECT payload FROM alert_events WHERE rule_id=$1 AND resolved_at IS NULL`, failRule).Scan(&failurePayload); err != nil || failurePayload["failure_reason"] != "Timeout" {
		t.Fatalf("classified failure payload = %#v %v", failurePayload, err)
	}
	if scalar(t, ctx, pool, `SELECT consecutive_count FROM alert_state WHERE rule_id=$1 AND node_id=$2`, failRule, testNodeID) != 2 {
		t.Fatal("rate-limited failure changed the consecutive failure count")
	}
	t.Log("PASS: intervening and trailing rate-limited results preserve active measurement alerts and streaks")
	recovery := testResult("73000000-0000-4000-8000-000000000009", base.Add(10*time.Minute), "ok", &ip, 100)
	*recovery.Ping = 10
	saveAlertResult(t, ctx, agent, recovery)
	for _, ruleID := range []string{pingRule, failRule} {
		if scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE rule_id=$1 AND resolved_at IS NOT NULL`, ruleID) != 1 {
			t.Fatalf("normal recovery result did not resolve rule %s", ruleID)
		}
	}
	t.Log("PASS: normal recovery results still resolve active measurement alerts")
}

func TestManualRateLimitedResultEmitsOneFinishedEventIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	addNode(t, ctx, pool, testNodeID, "alert-manual-rate-limit", time.Now().UTC().Add(-time.Hour), 30)
	store := integrationAlertStore(t, pool)
	failRule := addRule(t, ctx, store, "manual-rate-fail", alerts.RuleInput{Name: "Failures", Metric: "failed", Op: ">=", Value: 1, ForTests: 2, AllNodes: true, Severity: "warn", Channels: []string{"email"}, Enabled: true})
	agent := &agentapi.Postgres{Pool: pool, Hook: store}
	base := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	failure := testResult("74000000-0000-4000-8000-000000000001", base, "failed", nil, 0)
	failure.Engine = "ookla"
	failure.FailureClass = "timeout"
	saveAlertResult(t, ctx, agent, failure)
	manual := testResult("74000000-0000-4000-8000-000000000002", base.Add(time.Minute), "failed", nil, 0)
	manual.Engine = "ookla"
	manual.FailureClass = "rate_limited"
	manual.Manual = true
	unsafeError := "speedtest: rate_limited token=secret-token https://user:pass@example.test/api"
	manual.Error = &unsafeError
	saveAlertResult(t, ctx, agent, manual)
	if duplicate, err := agent.SaveResult(ctx, testNodeID, manual); err != nil || !duplicate {
		t.Fatalf("duplicate manual save: duplicate=%t err=%v", duplicate, err)
	}
	scheduled := testResult("74000000-0000-4000-8000-000000000003", base.Add(2*time.Minute), "failed", nil, 0)
	scheduled.Engine = "ookla"
	scheduled.FailureClass = "rate_limited"
	saveAlertResult(t, ctx, agent, scheduled)
	if duplicate, err := agent.SaveResult(ctx, testNodeID, manual); err != nil || !duplicate {
		t.Fatalf("late manual replay: duplicate=%t err=%v", duplicate, err)
	}
	second := testResult("74000000-0000-4000-8000-000000000004", base.Add(3*time.Minute), "failed", nil, 0)
	second.Engine = "ookla"
	second.FailureClass = "rate_limited"
	second.Manual = true
	saveAlertResult(t, ctx, agent, second)
	if duplicate, err := agent.SaveResult(ctx, testNodeID, second); err != nil || !duplicate {
		t.Fatalf("second manual replay: duplicate=%t err=%v", duplicate, err)
	}
	if scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE event_key='test.manual_finished' AND trigger_result_id=$1`, manual.ID) != 1 {
		t.Fatal("manual rate-limited result did not produce exactly one test.manual_finished event")
	}
	if scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE trigger_result_id=$1`, manual.ID) != 1 {
		t.Fatal("manual rate-limited result produced extra events")
	}
	if scalar(t, ctx, pool, `SELECT count(*) FROM alert_notification_outbox o JOIN alert_events e ON e.id=o.event_id WHERE e.trigger_result_id=$1`, manual.ID) != 1 {
		t.Fatal("manual rate-limited event was not queued through the transactional outbox exactly once")
	}
	var payload map[string]string
	if err := pool.QueryRow(ctx, `SELECT payload FROM alert_events WHERE event_key='test.manual_finished' AND trigger_result_id=$1`, manual.ID).Scan(&payload); err != nil || payload["failure_reason"] != failureclass.ShortLabel("rate_limited") {
		t.Fatalf("manual rate-limited payload = %#v %v", payload, err)
	}
	for _, id := range []string{manual.ID, second.ID} {
		if scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE event_key='test.manual_finished' AND trigger_result_id=$1 AND detail=$2 AND payload->>'failure_reason'=$2`, id, failureclass.ShortLabel("rate_limited")) != 1 {
			t.Fatalf("manual rate-limited result %s did not produce exactly one event with the safe classified detail", id)
		}
		if scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE trigger_result_id=$1`, id) != 1 {
			t.Fatalf("manual rate-limited result %s produced extra events", id)
		}
	}
	if scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE strpos(detail,'secret-token')>0`) != 0 {
		t.Fatal("unsafe raw provider error leaked into the event detail")
	}
	if scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE trigger_result_id=$1`, scheduled.ID) != 0 {
		t.Fatal("scheduled rate-limited result produced an event")
	}
	if scalar(t, ctx, pool, `SELECT consecutive_count FROM alert_state WHERE rule_id=$1 AND node_id=$2`, failRule, testNodeID) != 1 {
		t.Fatal("rate-limited results changed the consecutive failure count")
	}
	if scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE rule_id=$1`, failRule) != 0 {
		t.Fatal("rate-limited results opened a failure alert")
	}
	t.Log("PASS: manual rate-limited result emits one test.manual_finished with provider reason; scheduled, duplicate and late replay leave streaks and events unchanged")
}

// AC3: a manual rate-limited test.manual_finished event follows the alert quiet-hours delivery contract: it is held
// with zero send attempts while the window is in force, then delivered exactly once by the fake sender afterwards.
func TestManualRateLimitedEventHeldByQuietHoursIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	night := time.Date(2026, 11, 3, 18, 0, 0, 0, time.UTC) // 01:00 in Ho Chi Minh City
	addNode(t, ctx, pool, testNodeID, "alert-manual-quiet", night.Add(-time.Hour), 30)
	attempts := 0
	sender := integrationNotificationSender(func(_ context.Context, channel, _, _, _ string) error {
		attempts++
		if channel != "webhook" {
			return fmt.Errorf("unexpected channel %q", channel)
		}
		return nil
	})
	store, worker := integrationAlertStores(t, pool, []string{"webhook"}, sender)
	now := night
	worker.Now = func() time.Time { return now }
	if _, err := (&notify.EventStore{DB: pool}).UpdateEvent(ctx, "test.manual_finished", notify.EventPatch{Channels: []string{"webhook"}}); err != nil {
		t.Fatal("route manual finished event to webhook", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO settings(key,value) VALUES ('notifyQuietStart','"22:00"'),('notifyQuietEnd','"07:00"'),('notifyQuietTimezone','"Asia/Ho_Chi_Minh"'),('notifyQuietCritical','true')
		ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value`); err != nil {
		t.Fatal("configure quiet hours", err)
	}
	agent := &agentapi.Postgres{Pool: pool, Hook: store}
	manual := testResult("75000000-0000-4000-8000-000000000001", night, "failed", nil, 0)
	manual.Engine = "ookla"
	manual.FailureClass = "rate_limited"
	manual.Manual = true
	saveAlertResult(t, ctx, agent, manual)
	var eventID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM alert_events WHERE event_key='test.manual_finished' AND trigger_result_id=$1`, manual.ID).Scan(&eventID); err != nil {
		t.Fatalf("manual rate-limited event: %v", err)
	}
	if scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE id=$1 AND severity<>'crit'`, eventID) != 1 {
		t.Fatal("manual finished event must be non-critical so the critical exemption does not apply")
	}
	if scalar(t, ctx, pool, `SELECT count(*) FROM alert_notification_outbox WHERE event_id=$1`, eventID) != 1 {
		t.Fatal("manual rate-limited event was not queued for delivery")
	}
	if consumed, err := worker.Consume(ctx); err != nil || !consumed {
		t.Fatalf("consume manual event = %t, %v", consumed, err)
	}
	var deliveryID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM notification_deliveries WHERE event_id=$1`, eventID).Scan(&deliveryID); err != nil {
		t.Fatalf("manual event delivery: %v", err)
	}
	if scalar(t, ctx, pool, `SELECT count(*) FROM notification_deliveries`) != 1 {
		t.Fatal("manual event must create exactly one delivery")
	}
	for _, at := range []time.Time{night, night.Add(time.Minute)} {
		now = at
		if _, err := worker.Dispatch(ctx); err != nil {
			t.Fatal(err)
		}
		if d, err := worker.Delivery(ctx, deliveryID); err != nil || d.Status != "pending" || d.Attempts != 0 || attempts != 0 {
			t.Fatalf("manual event delivery held at %s: %+v err=%v sends=%d", at.Format(time.RFC3339), d, err, attempts)
		}
		if scalar(t, ctx, pool, `SELECT count(*) FROM notification_deliveries WHERE id=$1 AND next_attempt_at=$2`, deliveryID, at.Add(time.Minute)) != 1 {
			t.Fatalf("manual event delivery was not rescheduled by the quiet-hours hold at %s", at.Format(time.RFC3339))
		}
	}
	now = night.Add(6*time.Hour + 30*time.Minute) // 07:30 local, window over
	if _, err := worker.Dispatch(ctx); err != nil {
		t.Fatal(err)
	}
	if d, err := worker.Delivery(ctx, deliveryID); err != nil || d.Status != "sent" || d.Attempts != 1 || attempts != 1 {
		t.Fatalf("manual event released after the window: %+v err=%v sends=%d", d, err, attempts)
	}
	now = now.Add(time.Minute)
	if _, err := worker.Dispatch(ctx); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 || scalar(t, ctx, pool, `SELECT count(*) FROM notification_deliveries WHERE event_id=$1 AND status='sent'`, eventID) != 1 {
		t.Fatalf("released manual event must be delivered exactly once: sends=%d", attempts)
	}
	t.Log("PASS: manual rate-limited test.manual_finished is held with zero sends during quiet hours and delivered exactly once after the window")
}

func TestFailedMeasurementsDoNotRecoverQualityAlertsIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	addNode(t, ctx, pool, testNodeID, "quality-failure-edge", time.Now().UTC().Add(-time.Hour), 30)
	store := integrationAlertStore(t, pool)
	agent := &agentapi.Postgres{Pool: pool, Hook: store}
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	for index := 0; index < 2; index++ {
		item := qualityMeasurements(fmt.Sprintf("74100000-0000-4000-8000-%012x", index+1), base.Add(time.Duration(index)*time.Minute), 40, 10, 40, 15, 3)
		saveAlertResult(t, ctx, agent, item)
	}
	if got := activeQualityRules(t, ctx, pool); got != 5 {
		t.Fatalf("active quality rules = %d, want 5", got)
	}
	failed := testResult("74100000-0000-4000-8000-000000000003", base.Add(2*time.Minute), "failed", nil, 0)
	failed.FailureClass = "timeout"
	saveAlertResult(t, ctx, agent, failed)
	staleFailed := testResult("74100000-0000-4000-8000-000000000006", base.Add(90*time.Second), "failed", nil, 0)
	staleFailed.FailureClass = "timeout"
	saveAlertResult(t, ctx, agent, staleFailed)
	var evaluated time.Time
	if err := pool.QueryRow(ctx, `SELECT s.last_evaluated_at FROM alert_state s JOIN alert_rules r ON r.id=s.rule_id
		WHERE s.node_id=$1 AND r.metric='ping' AND r.node_ids IS NULL AND r.engine IS NULL`, testNodeID).Scan(&evaluated); err != nil || !evaluated.Equal(base.Add(2*time.Minute)) {
		t.Fatalf("unobserved metric timestamp = %s, want monotonic %s: %v", evaluated, base.Add(2*time.Minute), err)
	}
	rateLimited := testResult("74100000-0000-4000-8000-000000000004", base.Add(3*time.Minute), "failed", nil, 0)
	rateLimited.FailureClass = "rate_limited"
	saveAlertResult(t, ctx, agent, rateLimited)
	if got := activeQualityRules(t, ctx, pool); got != 5 {
		t.Fatalf("failed measurements resolved quality rules: %d remain active", got)
	}
	recovery := qualityMeasurements("74100000-0000-4000-8000-000000000005", base.Add(4*time.Minute), 90, 45, 5, 2, 0)
	saveAlertResult(t, ctx, agent, recovery)
	if got := activeQualityRules(t, ctx, pool); got != 0 {
		t.Fatalf("valid recovery measurement left %d quality rules active", got)
	}
	if got := scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE event_key='quality.recovered'`); got != 5 {
		t.Fatalf("quality recovery messages = %d, want 5", got)
	}
}

func TestBandwidthBudgetEventUsesMonthlyResultBytesIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	addNode(t, ctx, pool, testNodeID, "bandwidth-budget", time.Now().UTC().Add(-time.Hour), 30)
	store := integrationAlertStore(t, pool)
	if _, err := (&notify.EventStore{DB: pool}).UpdateEvent(ctx, "bandwidth.budget_80", notify.EventPatch{
		Thresholds: map[string]float64{"monthly_gb": 100},
	}); err != nil {
		t.Fatal("configure monthly budget:", err)
	}
	agent := &agentapi.Postgres{Pool: pool, Hook: store}
	base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	first := qualityMeasurements("74300000-0000-4000-8000-000000000001", base, 90, 45, 8, 2, 0)
	first.BytesDown, first.BytesUp = 70_000_000_000, 0
	saveAlertResult(t, ctx, agent, first)
	second := qualityMeasurements("74300000-0000-4000-8000-000000000002", base.Add(time.Hour), 90, 45, 8, 2, 0)
	second.BytesDown, second.BytesUp = 11_000_000_000, 0
	saveAlertResult(t, ctx, agent, second)
	var payload map[string]string
	if err := pool.QueryRow(ctx, `SELECT payload FROM alert_events WHERE event_key='bandwidth.budget_80'`).Scan(&payload); err != nil {
		t.Fatal("read crossed budget event:", err)
	}
	if payload["value"] != "81" || payload["expected"] != "100" || payload["pct"] != "81" {
		t.Fatalf("bandwidth event payload = %#v", payload)
	}
	if got := scalar(t, ctx, pool, `SELECT count(*) FROM alert_notification_outbox o JOIN alert_events e ON e.id=o.event_id WHERE e.event_key='bandwidth.budget_80'`); got != 1 {
		t.Fatalf("bandwidth delivery count = %d, want 1", got)
	}
}

func TestTestSuccessCooldownSuppressesDeliveryButKeepsHistoryIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	addNode(t, ctx, pool, testNodeID, "test-success-cooldown", time.Now().UTC().Add(-time.Hour), 30)
	cooldown := 300
	if _, err := (&notify.EventStore{DB: pool}).UpdateEvent(ctx, "test.success", notify.EventPatch{CooldownSeconds: &cooldown}); err != nil {
		t.Fatal("configure success cooldown:", err)
	}
	store := integrationAlertStore(t, pool)
	agent := &agentapi.Postgres{Pool: pool, Hook: store}
	base := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second)
	for index := 0; index < 2; index++ {
		result := qualityMeasurements(fmt.Sprintf("74400000-0000-4000-8000-%012x", index+1), base.Add(time.Duration(index)*time.Minute), 90, 45, 8, 2, 0)
		saveAlertResult(t, ctx, agent, result)
	}
	if events := scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE event_key='test.success'`); events != 2 {
		t.Fatalf("success history rows = %d, want 2", events)
	}
	if deliveries := scalar(t, ctx, pool, `SELECT count(*) FROM alert_notification_outbox o JOIN alert_events e ON e.id=o.event_id WHERE e.event_key='test.success'`); deliveries != 1 {
		t.Fatalf("success deliveries = %d, want cooldown to suppress the second send", deliveries)
	}
}

func qualityMeasurements(id string, ts time.Time, down, up, ping, jitter, loss float64) agentapi.Result {
	ip := "203.0.113.100"
	item := testResult(id, ts, "ok", &ip, down)
	item.Up, item.Ping, item.Jitter, item.Loss = &up, &ping, &jitter, &loss
	return item
}

func activeQualityRules(t *testing.T, ctx context.Context, pool *pgxpool.Pool) int {
	t.Helper()
	return scalar(t, ctx, pool, `SELECT count(*) FROM alert_state s JOIN alert_rules r ON r.id=s.rule_id
		WHERE s.node_id=$1 AND s.active AND r.metric IN ('down_pct','up_pct','ping','jitter','loss')`, testNodeID)
}

func TestEventThresholdScopesEditsAndEnginePayloadIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	addNode(t, ctx, pool, testNodeID, "quality-engine-edge", time.Now().UTC().Add(-time.Hour), 30)
	if _, err := pool.Exec(ctx, `UPDATE nodes SET installed_engines=ARRAY['ookla','librespeed'] WHERE id=$1`, testNodeID); err != nil {
		t.Fatal(err)
	}
	store := integrationAlertStore(t, pool)
	settings := &notify.EventStore{DB: pool}
	_, err := settings.UpdateEvent(ctx, "quality.download_low", notify.EventPatch{Thresholds: map[string]float64{"down_pct": 70.5, "for_tests": 3}})
	if err != nil {
		t.Fatal("configure global quality event:", err)
	}
	_, err = settings.UpdateEvent(ctx, "quality.ping_high", notify.EventPatch{Thresholds: map[string]float64{"ping": 10, "for_tests": 4}})
	if err != nil {
		t.Fatal("configure global ping event:", err)
	}
	var downloadRuleID, pingRuleID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM alert_rules WHERE metric='down_pct' AND node_ids IS NULL AND engine IS NULL`).Scan(&downloadRuleID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE alert_rules SET value=200,updated_at=clock_timestamp() WHERE metric='ping' AND node_ids IS NULL AND engine IS NULL`); err != nil {
		t.Fatal(err)
	}
	pingRuleID = addRule(t, ctx, store, "quality-node-ping", alerts.RuleInput{Name: "Node ping", Metric: "ping", Op: ">", Value: 50, ForTests: 1,
		NodeIDs: []string{testNodeID}, Severity: "warn", Channels: []string{"email"}, Enabled: true})
	engineRuleID := addRule(t, ctx, store, "quality-engine-download", alerts.RuleInput{Name: "LibreSpeed download", Metric: "down_pct", Op: "<", Value: 90, ForTests: 1,
		AllNodes: true, Engine: "librespeed", Severity: "warn", Channels: []string{"email"}, Enabled: true})
	addRule(t, ctx, store, "quality-engine-ping", alerts.RuleInput{Name: "LibreSpeed ping", Metric: "ping", Op: ">", Value: 40, ForTests: 1,
		AllNodes: true, Engine: "librespeed", Severity: "warn", Channels: []string{"email"}, Enabled: true})
	addRule(t, ctx, store, "quality-engine-jitter", alerts.RuleInput{Name: "LibreSpeed jitter", Metric: "jitter", Op: ">", Value: 20, ForTests: 1,
		AllNodes: true, Engine: "librespeed", Severity: "warn", Channels: []string{"email"}, Enabled: true})
	addRule(t, ctx, store, "quality-engine-loss", alerts.RuleInput{Name: "LibreSpeed loss", Metric: "loss", Op: ">", Value: 5, ForTests: 1,
		AllNodes: true, Engine: "librespeed", Severity: "warn", Channels: []string{"email"}, Enabled: true})
	agent := &agentapi.Postgres{Pool: pool, Hook: store}
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	for index := 0; index < 3; index++ {
		saveAlertResult(t, ctx, agent, qualityMeasurements(fmt.Sprintf("74200000-0000-4000-8000-%012x", index+1), base.Add(time.Duration(index)*time.Minute), 70, 20, 5, 2, 0))
	}
	if scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE rule_id=$1 AND resolved_at IS NULL`, downloadRuleID) != 1 {
		t.Fatal("event threshold override did not require three consecutive measurements")
	}
	var payload map[string]string
	if err := pool.QueryRow(ctx, `SELECT payload FROM alert_events WHERE rule_id=$1 AND resolved_at IS NULL`, downloadRuleID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if payload["threshold"] != "70.5% of expected" || payload["expected"] != "100 Mbps" || payload["value"] != "70 Mbps" {
		t.Fatalf("fractional quality trigger payload = %#v", payload)
	}
	ping := qualityMeasurements("74200000-0000-4000-8000-000000000004", base.Add(3*time.Minute), 90, 45, 60, 2, 0)
	saveAlertResult(t, ctx, agent, ping)
	if err := pool.QueryRow(ctx, `SELECT payload FROM alert_events WHERE rule_id=$1 AND resolved_at IS NULL`, pingRuleID).Scan(&payload); err != nil || payload["threshold"] != "50 ms" {
		t.Fatalf("node-specific threshold was overridden: %#v %v", payload, err)
	}
	libre := qualityMeasurements("74200000-0000-4000-8000-000000000005", base.Add(4*time.Minute), 85, 25, 35, 15, 4)
	libre.Engine = "librespeed"
	saveAlertResult(t, ctx, agent, libre)
	if err := pool.QueryRow(ctx, `SELECT payload FROM alert_events WHERE rule_id=$1`, engineRuleID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if payload["engine"] != "librespeed" || payload["download_limit"] != "90% of expected" || payload["ping_limit"] != "40" || payload["jitter_limit"] != "20" || payload["loss_limit"] != "5" || payload["expected"] != "100 Mbps" {
		t.Fatalf("LibreSpeed event used wrong measurements or limits: %#v", payload)
	}
	zone, _ := time.LoadLocation("Asia/Bangkok")
	wantSince := base.Add(4 * time.Minute).In(zone).Format(time.RFC3339)
	if _, err := time.Parse(time.RFC3339, payload["since"]); err != nil || payload["since"] != wantSince {
		t.Fatalf("quality onset is not an owner-zone timestamp: %q %v", payload["since"], err)
	}
	libreRecovery := qualityMeasurements("74200000-0000-4000-8000-000000000008", base.Add(5*time.Minute), 95, 45, 35, 15, 4)
	libreRecovery.Engine = "librespeed"
	saveAlertResult(t, ctx, agent, libreRecovery)
	if err := pool.QueryRow(ctx, `SELECT payload FROM alert_events WHERE event_key='quality.recovered' AND trigger_result_id=$1`, libreRecovery.ID).Scan(&payload); err != nil {
		t.Fatal("read LibreSpeed recovery payload:", err)
	}
	if payload["engine"] != "librespeed" || payload["download_limit"] != "90% of expected" || payload["ping_limit"] != "40" || payload["jitter_limit"] != "20" || payload["loss_limit"] != "5" {
		t.Fatalf("LibreSpeed recovery used wrong engine limits: %#v", payload)
	}
	if _, err := pool.Exec(ctx, `UPDATE alert_rules SET value=72,for_tests=1,updated_at=clock_timestamp()+interval '1 second' WHERE id=$1`, downloadRuleID); err != nil {
		t.Fatal(err)
	}
	recovery := qualityMeasurements("74200000-0000-4000-8000-000000000006", base.Add(5*time.Minute), 90, 45, 5, 2, 0)
	saveAlertResult(t, ctx, agent, recovery)
	changed := qualityMeasurements("74200000-0000-4000-8000-000000000007", base.Add(6*time.Minute), 71, 20, 5, 2, 0)
	saveAlertResult(t, ctx, agent, changed)
	if err := pool.QueryRow(ctx, `SELECT payload FROM alert_events WHERE rule_id=$1 ORDER BY ts DESC LIMIT 1`, downloadRuleID).Scan(&payload); err != nil || payload["threshold"] != "72% of expected" {
		t.Fatalf("subsequent rule edit was hidden by migrated event settings: %#v %v", payload, err)
	}
}

func testResult(id string, ts time.Time, status string, ip *string, down float64) agentapi.Result {
	result := agentapi.Result{ID: id, TS: ts.UTC().Format(time.RFC3339Nano), Status: status, IP: ip,
		Threads: 1, BytesDown: 10, BytesUp: 5, Duration: 1, Raw: []byte(`{}`), Warnings: []string{}}
	if status == "failed" {
		message := "fixture failure"
		result.Error = &message
		return result
	}
	up, ping, serverID := 20.0, 8.0, 1
	result.Down, result.Up, result.Ping = &down, &up, &ping
	result.ServerID = &serverID
	result.Server = &agentapi.Server{ID: &serverID, Name: "Fixture", Host: "fixture.example"}
	return result
}

func TestIncrementalStreakRestartResolutionAndRuleLifecycleIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	addNode(t, ctx, pool, testNodeID, "alert-edge", time.Now().UTC().Add(-time.Hour), 30)
	store := integrationAlertStore(t, pool)
	store.Now = func() time.Time { return time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC) }
	in := alerts.RuleInput{Name: "Two failures", Metric: "failed", Op: ">=", Value: 1, ForTests: 2,
		AllNodes: true, Severity: "crit", Channels: []string{"email", "webhook"}, Enabled: true}
	id := addRule(t, ctx, store, "rule-create-1", in)

	created, replay, err := store.CreateRule(ctx, "owner:alerts-test", "rule-create-1", in)
	if err != nil || !replay {
		t.Fatalf("same create key replay = %t, %v", replay, err)
	}
	var replayed struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(created, &replayed) != nil || replayed.ID != id {
		t.Fatal("create replay returned a different rule")
	}
	changed := in
	changed.Name = "Different request"
	if _, _, err = store.CreateRule(ctx, "owner:alerts-test", "rule-create-1", changed); !errors.Is(err, alerts.ErrConflict) {
		t.Fatalf("same idempotency key with a different body = %v", err)
	}
	if _, _, err = store.CreateRule(ctx, "owner:alerts-test", "missing-node", alerts.RuleInput{Name: "missing", Metric: "ping", Op: ">", Value: 1,
		ForTests: 1, NodeIDs: []string{"20000000-0000-4000-8000-000000000099"}, Severity: "warn", Channels: []string{"email"}, Enabled: true}); !errors.Is(err, alerts.ErrInvalid) {
		t.Fatalf("unknown selected node error = %v", err)
	}

	agent := &agentapi.Postgres{Pool: pool, Hook: store}
	first := testResult("30000000-0000-4000-8000-000000000001", time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC), "failed", nil, 0)
	second := testResult("30000000-0000-4000-8000-000000000002", time.Date(2026, 11, 3, 10, 30, 0, 0, time.UTC), "failed", nil, 0)
	third := testResult("30000000-0000-4000-8000-000000000003", time.Date(2026, 11, 3, 11, 0, 0, 0, time.UTC), "failed", nil, 0)
	for _, item := range []agentapi.Result{first, second} {
		if duplicate, err := agent.SaveResult(ctx, testNodeID, item); err != nil || duplicate {
			t.Fatalf("save failure result: duplicate=%t err=%v", duplicate, err)
		}
	}
	opened := scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE rule_id=$1`, id)
	var stateCount int
	var stateActive bool
	if err := pool.QueryRow(ctx, `SELECT consecutive_count,active FROM alert_state WHERE rule_id=$1 AND node_id=$2`, id, testNodeID).Scan(&stateCount, &stateActive); err != nil {
		t.Fatal("read failed-run streak state:", err)
	}
	if opened != 1 {
		t.Fatalf("two failed results should open one event: events=%d streak=%d active=%t", opened, stateCount, stateActive)
	}
	if duplicate, err := agent.SaveResult(ctx, testNodeID, second); err != nil || !duplicate {
		t.Fatalf("duplicate result replay = %t, %v", duplicate, err)
	}
	// A new store instance represents a center restart; the persisted active event
	// and streak must continue without reopening or duplicating the notification.
	restarted := integrationAlertStore(t, pool)
	restarted.Now = store.Now
	agent.Hook = restarted
	if duplicate, err := agent.SaveResult(ctx, testNodeID, third); err != nil || duplicate {
		t.Fatalf("post-restart result = duplicate %t, %v", duplicate, err)
	}
	if scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE rule_id=$1`, id) != 1 || scalar(t, ctx, pool, `SELECT count(*) FROM alert_notification_outbox WHERE event_id IN (SELECT id FROM alert_events WHERE rule_id=$1)`, id) != 1 {
		t.Fatal("restart duplicated an active alert event or its notification handoff")
	}
	knownIP := "203.0.113.21"
	good := testResult("30000000-0000-4000-8000-000000000004", time.Date(2026, 11, 3, 11, 30, 0, 0, time.UTC), "ok", &knownIP, 90)
	if _, err := agent.SaveResult(ctx, testNodeID, good); err != nil {
		t.Fatal("save streak-breaking result:", err)
	}
	events, total, err := restarted.ListEvents(ctx, alerts.EventFilter{State: "all"}, 1, 25)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	var ruleEvent *alerts.Event
	for i := range events {
		if events[i].RuleID != nil && *events[i].RuleID == id {
			ruleEvent = &events[i]
			break
		}
	}
	if ruleEvent == nil || ruleEvent.ResolvedAt == nil || total < 1 {
		t.Fatalf("streak-breaking result did not resolve the event: total=%d events=%+v", total, events)
	}
	event, etag, err := restarted.GetEvent(ctx, ruleEvent.ID)
	if err != nil {
		t.Fatal(err)
	}
	acked, newETag, err := restarted.Acknowledge(ctx, event.ID, true, etag)
	if err != nil || !acked.Acked || newETag == etag {
		t.Fatalf("acknowledge event: acked=%t ETags=%q/%q err=%v", acked.Acked, etag, newETag, err)
	}
	if _, _, err = restarted.Acknowledge(ctx, event.ID, false, etag); !errors.Is(err, alerts.ErrStale) {
		t.Fatalf("stale acknowledgement error = %v", err)
	}
	if _, _, err = restarted.Acknowledge(ctx, event.ID, false, newETag); err != nil {
		t.Fatal("reopen acknowledgement:", err)
	}
	openEvents, total, err := restarted.ListEvents(ctx, alerts.EventFilter{State: "open"}, 1, 25)
	reopened := false
	for _, candidate := range openEvents {
		if candidate.ID == event.ID && !candidate.Acked && candidate.ResolvedAt != nil {
			reopened = true
		}
	}
	if err != nil || total < 1 || !reopened {
		t.Fatalf("reopened event was not in open activity: total=%d reopened=%t err=%v", total, reopened, err)
	}
	jobID, err := restarted.AcknowledgeAll(ctx)
	if err != nil || jobID == "" {
		t.Fatalf("acknowledge all: %q %v", jobID, err)
	}
	if scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE acked=false`) != 0 {
		t.Fatal("every event that was open must be acknowledged")
	}
	if scalar(t, ctx, pool, `SELECT count(*) FROM maintenance_jobs WHERE id=$1 AND status='succeeded' AND kind='alerts-acknowledge-all'`, jobID) != 1 {
		t.Fatal("the bulk acknowledgement must be recorded as a succeeded job")
	}
	if again, err := restarted.AcknowledgeAll(ctx); err != nil || again == jobID {
		t.Fatalf("a second bulk acknowledgement is a new, harmless job: %q %v", again, err)
	}
	if after, _, err := restarted.GetEvent(ctx, event.ID); err != nil || !after.Acked {
		t.Fatalf("the reopened event must be acknowledged again: %+v %v", after, err)
	}

	rule, ruleETag, err := restarted.GetRule(ctx, id)
	if err != nil || rule.Revision != 1 {
		t.Fatalf("get rule revision: %+v etag=%q err=%v", rule, ruleETag, err)
	}
	replacement := in
	replacement.Name = "Updated failures"
	if _, _, err = restarted.ReplaceRule(ctx, id, replacement, `"stale"`); !errors.Is(err, alerts.ErrStale) {
		t.Fatalf("stale rule replacement error = %v", err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO notification_deliveries (id,event_id,channel,status,attempts)
		VALUES (gen_random_uuid(),$1,'email','sent',1)`, event.ID); err != nil {
		t.Fatal("seed delivery before rule edit:", err)
	}
	updated, updatedETag, err := restarted.ReplaceRule(ctx, id, replacement, ruleETag)
	if err != nil || updated.Revision != 2 || updatedETag == ruleETag {
		t.Fatalf("replace rule: revision=%d etag=%q/%q err=%v", updated.Revision, ruleETag, updatedETag, err)
	}
	if scalar(t, ctx, pool, `SELECT count(*) FROM alert_events e JOIN notification_deliveries d ON d.event_id=e.id
		WHERE e.id=$1 AND e.rule_id=$2 AND e.acked AND d.channel='email' AND d.status='sent' AND d.attempts=1`, event.ID, id) != 1 {
		t.Fatal("rule edit did not preserve event and delivery history")
	}
	if err = restarted.DeleteRule(ctx, id, ruleETag); !errors.Is(err, alerts.ErrStale) {
		t.Fatalf("stale rule deletion error = %v", err)
	}
	if err = restarted.DeleteRule(ctx, id, updatedETag); err != nil {
		t.Fatal("delete rule:", err)
	}
	if scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE id=$1 AND rule_id IS NULL`, event.ID) != 1 {
		t.Fatal("deleting a rule did not preserve its event history")
	}
	rows, count, err := restarted.ListRules(ctx, 1, 25)
	deletedRuleVisible := false
	for _, listed := range rows {
		if listed.ID == id {
			deletedRuleVisible = true
		}
	}
	if err != nil || count != 8 || deletedRuleVisible {
		t.Fatalf("deleted rule remains visible: count=%d deleted=%t err=%v", count, deletedRuleVisible, err)
	}
}

func TestObservedNetworkAndMedianEventsIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	addNode(t, ctx, pool, testNodeID, "observed-edge", time.Now().UTC().Add(-time.Hour), 30)
	if _, err := pool.Exec(ctx, `UPDATE nodes SET server_id=2 WHERE id=$1`, testNodeID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO notification_event_settings(event_key,enabled,severity,channels,thresholds) VALUES
		('network.server_differs',true,'warn',ARRAY['email'],'{}'),
		('quality.drop_vs_median',true,'warn',ARRAY['email'],'{"drop_pct":30}')`); err != nil {
		t.Fatal(err)
	}
	store := integrationAlertStore(t, pool)
	start := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)
	ip := "203.0.113.30"
	for i := 0; i < 3; i++ {
		result := testResult(fmt.Sprintf("30000000-0000-4000-8000-%012d", i+1), start.Add(time.Duration(i)*time.Hour), "ok", &ip, 100)
		isp := "Alpha ISP"
		result.EngineISP = &isp
		if _, err := (&agentapi.Postgres{Pool: pool, Hook: store}).SaveResult(ctx, testNodeID, result); err != nil {
			t.Fatal("save baseline:", err)
		}
	}
	result := testResult("30000000-0000-4000-8000-000000000004", start.Add(3*time.Hour), "ok", &ip, 30)
	isp := "Beta ISP"
	result.EngineISP = &isp
	if _, err := (&agentapi.Postgres{Pool: pool, Hook: store}).SaveResult(ctx, testNodeID, result); err != nil {
		t.Fatal("save changed result:", err)
	}
	if scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE node_id=$1 AND event_key='network.server_differs'`, testNodeID) != 4 {
		t.Fatal("pinned server mismatch events were not emitted")
	}
	if scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE node_id=$1 AND event_key='network.isp_changed' AND payload->>'old_isp'='Alpha ISP' AND payload->>'isp'='Beta ISP'`, testNodeID) != 1 {
		t.Fatal("ISP change payload was not emitted")
	}
	if scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE node_id=$1 AND event_key='quality.drop_vs_median' AND payload->>'threshold'='70.0'`, testNodeID) != 1 {
		t.Fatal("seven-day median drop event was not emitted")
	}
}

type fixedGeo struct{}

func (fixedGeo) Lookup(context.Context, string) (geo.Location, error) {
	return geo.Location{City: "Fixture city", Country: "ZZ"}, nil
}

func TestIPSignalDeduplicationAndRestartDrainIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	addNode(t, ctx, pool, testNodeID, "ip-edge", time.Now().UTC().Add(-time.Hour), 30)
	store := integrationAlertStore(t, pool)
	ruleID := addRule(t, ctx, store, "ip-rule", alerts.RuleInput{Name: "IP changed", Metric: "ip_changed", Op: "=", Value: 1,
		ForTests: 1, AllNodes: true, Severity: "info", Channels: []string{"email"}, Enabled: true})
	watcher := &ipwatch.Watcher{Offline: fixedGeo{}}
	agent := &agentapi.Postgres{Pool: pool, Hook: agentapi.ResultHookChain{watcher, store}}
	timestamp := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)
	for i, address := range []string{"203.0.113.1", "203.0.113.1", "203.0.113.2"} {
		ip := address
		item := testResult(fmt.Sprintf("31000000-0000-4000-8000-%012x", i+1), timestamp.Add(time.Duration(i)*30*time.Minute), "ok", &ip, 90)
		if duplicate, err := agent.SaveResult(ctx, testNodeID, item); err != nil || duplicate {
			t.Fatalf("save IP result: duplicate=%t err=%v", duplicate, err)
		}
	}
	if scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE rule_id=$1`, ruleID) != 1 || scalar(t, ctx, pool, `SELECT count(*) FROM ip_change_signals WHERE consumed_at IS NULL`) != 0 {
		t.Fatal("newest IP change was not turned into exactly one event and consumed signal")
	}
	var detail string
	if err := pool.QueryRow(ctx, `SELECT detail FROM alert_events WHERE rule_id=$1`, ruleID).Scan(&detail); err != nil || detail != "Changed from 203.0.113.1 to 203.0.113.2 (Fixture city)" {
		t.Fatalf("the IP change event must name the old and the new address: %q %v", detail, err)
	}
	latePath := &agentapi.Postgres{Pool: pool, Hook: watcher}
	lateIP := "203.0.113.3"
	late := testResult("31000000-0000-4000-8000-000000000004", timestamp.Add(90*time.Minute), "ok", &lateIP, 80)
	if _, err := latePath.SaveResult(ctx, testNodeID, late); err != nil {
		t.Fatal("save pending IP signal:", err)
	}
	if scalar(t, ctx, pool, `SELECT count(*) FROM ip_change_signals WHERE consumed_at IS NULL`) != 1 {
		t.Fatal("test did not leave one durable signal for restart recovery")
	}
	restarted := integrationAlertStore(t, pool)
	if drained, err := restarted.DrainSignals(ctx); err != nil || drained != 1 {
		t.Fatalf("restart signal drain = %d, %v", drained, err)
	}
	if scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE rule_id=$1`, ruleID) != 2 || scalar(t, ctx, pool, `SELECT count(*) FROM alert_notification_outbox WHERE event_id IN (SELECT id FROM alert_events WHERE rule_id=$1)`, ruleID) != 2 {
		t.Fatal("restart drain did not create exactly one event handoff for the new IP signal")
	}
	if err := pool.QueryRow(ctx, `SELECT detail FROM alert_events WHERE rule_id=$1 ORDER BY ts DESC LIMIT 1`, ruleID).Scan(&detail); err != nil || detail != "Changed from 203.0.113.2 to 203.0.113.3 (Fixture city)" {
		t.Fatalf("the drained IP change event must name the old and the new address: %q %v", detail, err)
	}
	if _, err := restarted.DrainSignals(ctx); err != nil {
		t.Fatal("empty repeated signal drain:", err)
	}
	if scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE rule_id=$1`, ruleID) != 2 {
		t.Fatal("repeated drain duplicated an IP event")
	}
}

func TestAC1InformationalIPChangeIsResolvedAndVisibleInActivityIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	started := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)
	addNode(t, ctx, pool, testNodeID, "info-ip-edge", started.Add(-time.Hour), 30)
	// Isolate the rule under test from the baseline IP rule seeded by migration 29.
	if _, err := pool.Exec(ctx, `UPDATE alert_rules SET enabled=false WHERE metric='ip_changed'`); err != nil {
		t.Fatal("disable default IP rule:", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO notification_event_settings(event_key,enabled,severity,channels,thresholds)
		VALUES ('network.ip_changed',true,'info',ARRAY['email','slack','telegram'],'{}')`); err != nil {
		t.Fatal("configure informational IP-change severity override:", err)
	}
	// Successful results emit their own Telegram outbox work. Keep this queue focused on the IP event.
	enabled := false
	if _, err := (&notify.EventStore{DB: pool}).UpdateEvent(ctx, "test.success", notify.EventPatch{Enabled: &enabled}); err != nil {
		t.Fatal("disable unrelated successful-result notifications:", err)
	}
	calls := make(map[string]int)
	sender := integrationNotificationSender(func(_ context.Context, channel, _, _, _ string) error {
		calls[channel]++
		return nil
	})
	store, worker := integrationAlertStores(t, pool, []string{"email", "slack"}, sender)
	onset := started.Add(30 * time.Minute)
	worker.Now = func() time.Time { return onset }
	ruleID := addRule(t, ctx, store, "info-ip-rule", alerts.RuleInput{
		Name: "IP changed", Metric: "ip_changed", Op: "=", Value: 1, ForTests: 1, AllNodes: true,
		Severity: "crit", Channels: []string{"email"}, Enabled: true,
	})
	watcher := &ipwatch.Watcher{Offline: fixedGeo{}}
	agent := &agentapi.Postgres{Pool: pool, Hook: agentapi.ResultHookChain{watcher, store}}
	var signalResultID string
	for index, address := range []string{"203.0.113.10", "203.0.113.11"} {
		ip := address
		signalResultID = fmt.Sprintf("32000000-0000-4000-8000-%012x", index+1)
		result := testResult(signalResultID, started.Add(time.Duration(index)*30*time.Minute), "ok", &ip, 90)
		if duplicate, err := agent.SaveResult(ctx, testNodeID, result); err != nil || duplicate {
			t.Fatalf("save IP result: duplicate=%t err=%v", duplicate, err)
		}
	}

	event := assertInformationalActivity(t, ctx, store, ruleID, onset)
	dispatchInformationalEvent(t, ctx, worker)
	replayIPSignal(t, ctx, pool, store, signalResultID)
	if got := assertInformationalActivity(t, ctx, store, ruleID, onset); got.ID != event.ID {
		t.Fatal("signal replay replaced the original event")
	}
	assertInformationalDelivery(t, ctx, pool, worker, ruleID, calls)
}

func dispatchInformationalEvent(t *testing.T, ctx context.Context, worker *notify.Store) {
	t.Helper()
	if consumed, err := worker.Consume(ctx); err != nil || !consumed {
		t.Fatalf("consume informational event = %t, %v", consumed, err)
	}
	for attempt := range 2 {
		if sent, err := worker.Dispatch(ctx); err != nil || !sent {
			t.Fatalf("dispatch informational delivery %d of 2 = %t, %v", attempt+1, sent, err)
		}
	}
}

func replayIPSignal(t *testing.T, ctx context.Context, pool *pgxpool.Pool, store *alerts.Store, resultID string) {
	t.Helper()
	// A duplicate SaveResult bypasses the alert hook. Replay the durable signal itself.
	tag, err := pool.Exec(ctx, `UPDATE ip_change_signals SET consumed_at=NULL WHERE result_id=$1 AND consumed_at IS NOT NULL`, resultID)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("requeue consumed IP signal = %d rows, %v", tag.RowsAffected(), err)
	}
	for _, want := range []int{1, 0} {
		if got, err := store.DrainSignals(ctx); err != nil || got != want {
			t.Fatalf("drained IP signals = %d, %v, want %d", got, err, want)
		}
	}
}

func assertInformationalDelivery(t *testing.T, ctx context.Context, pool *pgxpool.Pool, worker *notify.Store, ruleID string, calls map[string]int) {
	t.Helper()
	if consumed, err := worker.Consume(ctx); err != nil || consumed {
		t.Fatalf("unexpected handoff after replay = %t, %v", consumed, err)
	}
	if sent, err := worker.Dispatch(ctx); err != nil || sent {
		t.Fatalf("unexpected dispatch after replay = %t, %v", sent, err)
	}
	assertDeliveryCount(t, ctx, pool, ruleID, "email", 1)
	assertDeliveryCount(t, ctx, pool, ruleID, "slack", 1)
	assertDeliveryCount(t, ctx, pool, ruleID, "telegram", 0)
	if len(calls) != 2 || calls["email"] != 1 || calls["slack"] != 1 {
		t.Fatalf("sender calls = %v, want exactly one email and one Slack", calls)
	}
	if sent := scalar(t, ctx, pool, `SELECT count(*) FROM notification_deliveries d JOIN alert_events e ON e.id=d.event_id
		WHERE e.rule_id=$1 AND d.status='sent' AND d.attempts=1`, ruleID); sent != 2 {
		t.Fatalf("single-attempt sent deliveries = %d, want 2", sent)
	}
}

func assertInformationalActivity(t *testing.T, ctx context.Context, store *alerts.Store, ruleID string, onset time.Time) alerts.Event {
	t.Helper()
	e := singleRuleActivity(t, ctx, store, ruleID)
	if e.Severity != "info" || !e.Acked || e.ResolvedAt == nil || *e.ResolvedAt != e.TS || e.TS != onset.Format(time.RFC3339Nano) {
		t.Fatalf("expected acknowledged info resolved at onset, got %+v", e)
	}
	assertEventOpen(t, ctx, store, e.ID, false)
	return e
}

func listFixtureEvents(t *testing.T, ctx context.Context, store *alerts.Store, state string) []alerts.Event {
	t.Helper()
	events, total, err := store.ListEvents(ctx, alerts.EventFilter{State: state}, 1, 25)
	if err != nil || total != len(events) {
		t.Fatalf("read complete %s list: total=%d rows=%d err=%v", state, total, len(events), err)
	}
	return events
}

func singleRuleActivity(t *testing.T, ctx context.Context, store *alerts.Store, ruleID string) alerts.Event {
	t.Helper()
	var matches []alerts.Event
	for _, e := range listFixtureEvents(t, ctx, store, "all") {
		if e.RuleID != nil && *e.RuleID == ruleID {
			matches = append(matches, e)
		}
	}
	if len(matches) != 1 {
		t.Fatalf("rule activity rows = %d, want 1", len(matches))
	}
	return matches[0]
}

func assertEventOpen(t *testing.T, ctx context.Context, store *alerts.Store, id string, want bool) {
	t.Helper()
	events := listFixtureEvents(t, ctx, store, "open")
	found := slices.ContainsFunc(events, func(e alerts.Event) bool { return e.ID == id })
	if found != want {
		t.Fatalf("event in Open = %t, want %t", found, want)
	}
}

func TestAC2OfflineRuleUsesThreeScheduleIntervalsIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	old := time.Date(2026, 11, 3, 8, 0, 0, 0, time.UTC)
	addNode(t, ctx, pool, testNodeID, "offline-edge", old, 5)
	const ispID = "20000000-0000-4000-8000-0000000000a1"
	const resultID = "20000000-0000-4000-8000-0000000000a2"
	if _, err := pool.Exec(ctx, `INSERT INTO isps(id,asn,organisation,name) VALUES($1,64500,'Event ISP','Event ISP')`, ispID); err != nil {
		t.Fatal("seed event-time ISP:", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ip_addresses(ip,isp_id) VALUES('203.0.113.44',$1)`, ispID); err != nil {
		t.Fatal("seed event-time address:", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO results(id,node_id,ts,status,down_mbps,up_mbps,ping_ms,server_id,ip,threads,server,engine,isp_id)
		VALUES($1,$2,$3,'ok',80,40,8,1,'203.0.113.44',4,'{"id":1,"name":"fixture"}'::jsonb,'ookla',$4)`, resultID, testNodeID, old.Add(5*time.Minute), ispID); err != nil {
		t.Fatal("seed event-time result:", err)
	}
	now := old.Add(16 * time.Minute)
	store := integrationAlertStore(t, pool)
	store.Now = func() time.Time { return now }
	ruleID := addRule(t, ctx, store, "offline-rule", alerts.RuleInput{Name: "Node offline", Metric: "offline", Op: "=", Value: 1,
		ForTests: 1, AllNodes: true, Severity: "crit", Channels: []string{"email"}, Enabled: true})
	if err := store.EvaluateOffline(ctx); err != nil {
		t.Fatal("offline check:", err)
	}
	if err := store.EvaluateOffline(ctx); err != nil {
		t.Fatal("repeated offline check:", err)
	}
	eventID := checkOfflineAcknowledgment(t, ctx, pool, store, ruleID)
	assertAlertRuleEventISP(t, store, ctx, ruleID, ispID)
	if _, err := pool.Exec(ctx, `DELETE FROM results WHERE id=$1`, resultID); err != nil {
		t.Fatal("delete retained trigger context result:", err)
	}
	assertAlertRuleEventISP(t, store, ctx, ruleID, ispID)
	if _, err := pool.Exec(ctx, `UPDATE nodes SET last_seen_at=$2 WHERE id=$1`, testNodeID, now); err != nil {
		t.Fatal("restore node heartbeat")
	}
	now = now.Add(time.Minute)
	if err := store.EvaluateOffline(ctx); err != nil {
		t.Fatal("online recovery check:", err)
	}
	assertOfflineRecovery(t, ctx, store, eventID, now)
}

func checkOfflineAcknowledgment(t *testing.T, ctx context.Context, pool *pgxpool.Pool, store *alerts.Store, ruleID string) string {
	t.Helper()
	if scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE rule_id=$1`, ruleID) != 1 ||
		scalar(t, ctx, pool, `SELECT count(*) FROM alert_notification_outbox WHERE event_id IN (SELECT id FROM alert_events WHERE rule_id=$1)`, ruleID) != 1 {
		t.Fatal("three missed intervals did not open one offline alert and handoff")
	}
	id := singleRuleActivity(t, ctx, store, ruleID).ID
	e, etag, err := store.GetEvent(ctx, id)
	if err != nil || e.Severity != "crit" || e.ResolvedAt != nil || e.Acked {
		t.Fatalf("expected ongoing unacknowledged critical event: %+v, %v", e, err)
	}
	assertEventOpen(t, ctx, store, id, true)
	for _, ack := range []bool{true, false} {
		_, etag, err = store.Acknowledge(ctx, id, ack, etag)
		if err != nil {
			t.Fatalf("set acknowledgment to %t: %v", ack, err)
		}
		assertAlertActive(t, ctx, pool, ruleID)
		assertEventOpen(t, ctx, store, id, !ack)
	}
	return id
}

func assertOfflineRecovery(t *testing.T, ctx context.Context, store *alerts.Store, id string, now time.Time) {
	t.Helper()
	e, etag, err := store.GetEvent(ctx, id)
	if err != nil || e.Acked || e.ResolvedAt == nil || *e.ResolvedAt != now.Format(time.RFC3339Nano) {
		t.Fatalf("expected recovery without acknowledgment: %+v, %v", e, err)
	}
	assertEventOpen(t, ctx, store, id, true)
	if _, _, err := store.Acknowledge(ctx, id, true, etag); err != nil {
		t.Fatal("acknowledge recovered event:", err)
	}
	assertEventOpen(t, ctx, store, id, false)
}

func TestAC3AcknowledgeAllClearsOpenInformationalAlertsAndKeepsActivityIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	const eventID = "90000000-0000-4000-8000-000000000001"
	openedAt := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)
	addNode(t, ctx, pool, testNodeID, "historic-info-edge", openedAt.Add(-time.Hour), 30)
	if _, err := pool.Exec(ctx, `INSERT INTO alert_events(id,node_id,severity,ts,title,detail,acked,event_key)
		VALUES ($1,$2,'info',$3,'Historic IP change','Recorded before the informational resolution rule.',false,'network.ip_changed')`, eventID, testNodeID, openedAt); err != nil {
		t.Fatal("seed historic open informational alert:", err)
	}
	store := integrationAlertStore(t, pool)
	store.Now = func() time.Time { return openedAt.Add(time.Minute) }
	if open := listFixtureEvents(t, ctx, store, "open"); len(open) != 1 || open[0].ID != eventID {
		t.Fatalf("expected the historic event in Open: %+v", open)
	}
	jobID, err := store.AcknowledgeAll(ctx)
	if err != nil || jobID == "" {
		t.Fatalf("acknowledge all: job=%q err=%v", jobID, err)
	}
	if open := listFixtureEvents(t, ctx, store, "open"); len(open) != 0 {
		t.Fatalf("unexpected events in Open after acknowledge-all: %+v", open)
	}
	assertHistoricActivity(t, ctx, pool, store, eventID)
}

func assertHistoricActivity(t *testing.T, ctx context.Context, pool *pgxpool.Pool, store *alerts.Store, eventID string) {
	t.Helper()
	activity := listFixtureEvents(t, ctx, store, "all")
	if len(activity) != 1 || activity[0].ID != eventID || !activity[0].Acked || activity[0].ResolvedAt != nil {
		t.Fatalf("historic alert activity after acknowledge-all: %+v", activity)
	}
	if scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE id=$1`, eventID) != 1 {
		t.Fatal("acknowledge-all must keep the historic alert row")
	}
}

func assertAlertRuleEventISP(t *testing.T, store *alerts.Store, ctx context.Context, ruleID, ispID string) {
	t.Helper()
	events, total, err := store.ListEvents(ctx, alerts.EventFilter{State: "all", ISPID: ispID}, 1, 25)
	if err != nil {
		t.Fatal("list events by ISP:", err)
	}
	for _, event := range events {
		if event.RuleID != nil && *event.RuleID == ruleID && event.ISPID != nil && *event.ISPID == ispID {
			return
		}
	}
	t.Fatalf("result-less offline event ISP attribution: total=%d events=%+v", total, events)
}

func TestOfflineCooldownRepeatsAndRebreachesRemainTrackedIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	addNode(t, ctx, pool, testNodeID, "offline-repeat-edge", base, 5)
	if _, err := pool.Exec(ctx, `INSERT INTO notification_event_settings(event_key,enabled,severity,channels,thresholds,cooldown_seconds,repeat_seconds)
		VALUES('node.offline',true,'crit',ARRAY['email'],'{}',300,60)`); err != nil {
		t.Fatal(err)
	}
	var ruleID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM alert_rules WHERE metric='offline' AND node_ids IS NULL AND engine IS NULL`).Scan(&ruleID); err != nil {
		t.Fatal(err)
	}
	now := base.Add(16 * time.Minute)
	store := integrationAlertStore(t, pool)
	store.Now = func() time.Time { return now }
	agentOfflineCheck(t, store, ctx)
	now = now.Add(61 * time.Second)
	agentOfflineCheck(t, store, ctx)
	assertOfflineRepeatRows(t, ctx, pool, ruleID, 2, 1, 1)
	if _, err := pool.Exec(ctx, `UPDATE nodes SET last_seen_at=$2 WHERE id=$1`, testNodeID, now); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	agentOfflineCheck(t, store, ctx)
	if _, err := pool.Exec(ctx, `UPDATE nodes SET last_seen_at=$2 WHERE id=$1`, testNodeID, base.Add(6*time.Minute)); err != nil {
		t.Fatal(err)
	}
	now = base.Add(21 * time.Minute)
	agentOfflineCheck(t, store, ctx)
	assertOfflineRepeatRows(t, ctx, pool, ruleID, 3, 1, 2)
	now = now.Add(61 * time.Second)
	agentOfflineCheck(t, store, ctx)
	assertOfflineRepeatRows(t, ctx, pool, ruleID, 4, 1, 2)
	if _, err := pool.Exec(ctx, `UPDATE nodes SET last_seen_at=$2 WHERE id=$1`, testNodeID, now); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	agentOfflineCheck(t, store, ctx)
	assertOfflineRepeatRows(t, ctx, pool, ruleID, 4, 0, 2)
	t.Log("PASS: offline cooldown suppresses delivery without losing the open event; repeat events resolve; recovery and rebreach stay tracked")
}

func agentOfflineCheck(t *testing.T, store *alerts.Store, ctx context.Context) {
	t.Helper()
	if err := store.EvaluateOffline(ctx); err != nil {
		t.Fatal("offline evaluation:", err)
	}
}

func assertOfflineRepeatRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool, ruleID string, wantEvents, wantOpen, wantOutbox int) {
	t.Helper()
	events := scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE rule_id=$1`, ruleID)
	open := scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE rule_id=$1 AND resolved_at IS NULL`, ruleID)
	outbox := scalar(t, ctx, pool, `SELECT count(*) FROM alert_notification_outbox WHERE event_id IN (SELECT id FROM alert_events WHERE rule_id=$1)`, ruleID)
	if events != wantEvents || open != wantOpen || outbox != wantOutbox {
		t.Fatalf("offline event counts = %d/%d/%d, want %d/%d/%d", events, open, outbox, wantEvents, wantOpen, wantOutbox)
	}
}

type previewFixture struct {
	Nodes []struct {
		ID           string  `json:"id"`
		Name         string  `json:"name"`
		ExpectedDown float64 `json:"expectedDown"`
		ExpectedUp   float64 `json:"expectedUp"`
		Interval     int     `json:"interval"`
		Enabled      bool    `json:"enabled"`
	} `json:"nodes"`
	Rules []struct {
		ID       string          `json:"id"`
		Name     string          `json:"name"`
		Metric   string          `json:"metric"`
		Op       string          `json:"op"`
		Value    float64         `json:"value"`
		ForTests int             `json:"forTests"`
		Nodes    json.RawMessage `json:"nodes"`
		Severity string          `json:"severity"`
		Channels []string        `json:"channels"`
		Enabled  bool            `json:"enabled"`
	} `json:"rules"`
	Results []struct {
		NodeID       string   `json:"nodeId"`
		TS           int64    `json:"ts"`
		Status       string   `json:"status"`
		FailureClass string   `json:"failureClass"`
		Down         *float64 `json:"down"`
		Up           *float64 `json:"up"`
		Ping         *float64 `json:"ping"`
		Jitter       *float64 `json:"jitter"`
		Loss         *float64 `json:"loss"`
		IP           *string  `json:"ip"`
		Error        *string  `json:"error"`
	} `json:"results"`
	Events []struct {
		RuleID     string `json:"ruleId"`
		NodeID     string `json:"nodeId"`
		Severity   string `json:"severity"`
		TS         int64  `json:"ts"`
		ResolvedAt *int64 `json:"resolvedAt"`
		Title      string `json:"title"`
		Detail     string `json:"detail"`
		Acked      bool   `json:"acked"`
	} `json:"events"`
	Geos map[string]struct {
		City string `json:"city"`
	} `json:"geos"`
}

const previewScript = `
const fs = require('node:fs');
const vm = require('node:vm');
const fixedNow = Date.UTC(2026, 10, 3, 12, 0, 0, 0);
class FixedDate extends Date { static now() { return fixedNow; } }
const context = {window: {}, location: {search: '?demo=1'}, URLSearchParams, Date: FixedDate, console,
  localStorage: {getItem() { return null; }, setItem() {}, removeItem() {}}};
vm.createContext(context);
for (const file of ['i18n.js', 'seed.js', 'store.js'])
  vm.runInContext(fs.readFileSync('../../../ui/assets/js/' + file, 'utf8'), context);
const ST = context.window.ST;
const ips = [...new Set(ST.state.results.map(result => result.ip).filter(Boolean))];
const geos = Object.fromEntries(ips.map(ip => [ip, ST.geo(ip)]));
process.stdout.write(JSON.stringify({nodes: ST.nodes(), rules: ST.rules(), results: ST.state.results,
  events: ST.events(), geos}));
`

func loadPreviewFixture(t *testing.T) previewFixture {
	t.Helper()
	command := exec.Command("node", "-e", previewScript)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("run approved UI preview fixture: %v: %s", err, output)
	}
	var fixture previewFixture
	if err := json.Unmarshal(output, &fixture); err != nil {
		t.Fatalf("decode UI preview fixture: %v", err)
	}
	return fixture
}

type eventSignature struct {
	RuleID, NodeID, Severity string
	TS                       int64
	ResolvedAt               int64
	HasResolution            bool
	Title, Detail            string
	Acked                    bool
}

func missingEventSignatures(want, got []eventSignature) []eventSignature {
	counts := make(map[eventSignature]int, len(got))
	for _, event := range got {
		counts[event]++
	}
	var missing []eventSignature
	for _, event := range want {
		if counts[event] == 0 {
			missing = append(missing, event)
			continue
		}
		counts[event]--
	}
	return missing
}

func deref(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func TestThirtyDayReplayMatchesApprovedUIPreviewIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	fixture := loadPreviewFixture(t)
	if len(fixture.Nodes) != 5 || len(fixture.Results) < 7000 || len(fixture.Events) == 0 {
		t.Fatalf("preview fixture was incomplete: %d nodes, %d results, %d events", len(fixture.Nodes), len(fixture.Results), len(fixture.Events))
	}
	nodeIDs := make(map[string]string, len(fixture.Nodes))
	for i, node := range fixture.Nodes {
		id := fmt.Sprintf("40000000-0000-4000-8000-%012x", i+1)
		nodeIDs[node.ID] = id
		addNode(t, ctx, pool, id, "replay-"+node.Name, time.UnixMilli(fixture.Results[0].TS).UTC().Add(-24*time.Hour), node.Interval)
		if _, err := pool.Exec(ctx, `UPDATE nodes SET expected_down_mbps=$2,expected_up_mbps=$3,enabled=$4 WHERE id=$1`, id, node.ExpectedDown, node.ExpectedUp, node.Enabled); err != nil {
			t.Fatal("set preview node expectations")
		}
		if _, err := pool.Exec(ctx, `UPDATE schedules SET enabled=$2 WHERE node_id=$1`, id, node.Enabled); err != nil {
			t.Fatal("set preview schedule state")
		}
	}
	store := integrationAlertStore(t, pool)
	ruleIDs := make(map[string]string, len(fixture.Rules))
	for i, rule := range fixture.Rules {
		input := alerts.RuleInput{Name: rule.Name, Metric: rule.Metric, Op: rule.Op, Value: rule.Value, ForTests: rule.ForTests,
			Severity: rule.Severity, Channels: rule.Channels, Enabled: rule.Enabled}
		if string(rule.Nodes) == `"all"` {
			input.AllNodes = true
		} else {
			var selected []string
			if err := json.Unmarshal(rule.Nodes, &selected); err != nil {
				t.Fatal("decode preview rule scope")
			}
			for _, id := range selected {
				input.NodeIDs = append(input.NodeIDs, nodeIDs[id])
			}
		}
		ruleIDs[rule.ID] = addRule(t, ctx, store, fmt.Sprintf("preview-rule-%d", i), input)
	}
	for ip, location := range fixture.Geos {
		geoJSON, err := json.Marshal(geo.Location{City: location.City, Country: "VN"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO ip_addresses(ip,geo,source,looked_up_at) VALUES ($1,$2::jsonb,'preview-fixture',now()) ON CONFLICT(ip) DO UPDATE SET geo=EXCLUDED.geo,source=EXCLUDED.source,looked_up_at=EXCLUDED.looked_up_at`, ip, geoJSON); err != nil {
			t.Fatal("seed preview geolocation")
		}
	}
	watcher := &ipwatch.Watcher{}
	agent := &agentapi.Postgres{Pool: pool, Hook: agentapi.ResultHookChain{watcher, store}}
	for i, sample := range fixture.Results {
		id := fmt.Sprintf("50000000-0000-4000-8000-%012x", i+1)
		result := agentapi.Result{ID: id, TS: time.UnixMilli(sample.TS).UTC().Format(time.RFC3339Nano), Status: sample.Status,
			FailureClass: sample.FailureClass, Down: sample.Down, Up: sample.Up, Ping: sample.Ping, Jitter: sample.Jitter, Loss: sample.Loss, IP: sample.IP,
			Threads: 1, BytesDown: 1, BytesUp: 1, Duration: 1, Raw: []byte(`{}`), Warnings: []string{}}
		switch {
		case result.Status != "failed":
			serverID := 1
			result.ServerID = &serverID
			result.Server = &agentapi.Server{ID: &serverID, Name: "Preview fixture", Host: "preview.example"}
		case sample.Error != nil:
			result.Error = sample.Error
		default:
			message := "Preview fixture failure"
			result.Error = &message
		}
		if duplicate, err := agent.SaveResult(ctx, nodeIDs[sample.NodeID], result); err != nil || duplicate {
			t.Fatalf("replay result %d: duplicate=%t err=%v", i, duplicate, err)
		}
	}
	var actual []alerts.Event
	for page := 1; ; page++ {
		batch, total, err := store.ListEvents(ctx, alerts.EventFilter{State: "all"}, page, 100)
		if err != nil {
			t.Fatal("list replayed alert events:", err)
		}
		actual = append(actual, batch...)
		if len(actual) >= total {
			break
		}
	}
	actualSet := make([]eventSignature, 0, len(actual))
	for _, event := range actual {
		if event.RuleID == nil {
			continue // catalog-only notifications (test.success/recovery) are outside the preview alert fixture
		}
		if _, fixtureRule := fixtureRuleID(ruleIDs, *event.RuleID); !fixtureRule {
			continue // migration-seeded defaults are outside the preview rule set
		}
		var ts time.Time
		ts, err := time.Parse(time.RFC3339Nano, event.TS)
		if err != nil {
			t.Fatal(err)
		}
		signature := eventSignature{RuleID: deref(event.RuleID), NodeID: deref(event.NodeID), Severity: event.Severity, TS: ts.UnixMilli(), Title: event.Title, Detail: event.Detail, Acked: event.Acked}
		if event.ResolvedAt != nil {
			resolved, parseErr := time.Parse(time.RFC3339Nano, *event.ResolvedAt)
			if parseErr != nil {
				t.Fatal(parseErr)
			}
			signature.ResolvedAt, signature.HasResolution = resolved.UnixMilli(), true
		}
		actualSet = append(actualSet, signature)
	}
	expectedSet := make([]eventSignature, 0, len(fixture.Events))
	for _, event := range fixture.Events {
		signature := eventSignature{RuleID: ruleIDs[event.RuleID], NodeID: nodeIDs[event.NodeID], Severity: event.Severity,
			TS: event.TS, Title: event.Title, Detail: event.Detail, Acked: event.Acked}
		if event.ResolvedAt != nil {
			signature.ResolvedAt, signature.HasResolution = *event.ResolvedAt, true
		}
		expectedSet = append(expectedSet, signature)
	}
	order := func(values []eventSignature) {
		sort.Slice(values, func(i, j int) bool {
			a, b := values[i], values[j]
			if a.RuleID != b.RuleID {
				return a.RuleID < b.RuleID
			}
			if a.NodeID != b.NodeID {
				return a.NodeID < b.NodeID
			}
			return a.TS < b.TS
		})
	}
	order(actualSet)
	order(expectedSet)
	if len(actualSet) != len(expectedSet) {
		t.Fatalf("30-day replay event count differs: center=%d preview=%d missing=%+v extra=%+v",
			len(actualSet), len(expectedSet), missingEventSignatures(expectedSet, actualSet), missingEventSignatures(actualSet, expectedSet))
	}
	for i := range actualSet {
		if actualSet[i] != expectedSet[i] {
			t.Fatalf("30-day replay event %d differs:\ncenter:  %+v\npreview: %+v", i, actualSet[i], expectedSet[i])
		}
	}
	t.Logf("PASS: replayed %d fixture results; center and preview produced %d identical alert events", len(fixture.Results), len(actualSet))
}

func fixtureRuleID(ruleIDs map[string]string, id string) (string, bool) {
	for previewID, storedID := range ruleIDs {
		if storedID == id {
			return previewID, true
		}
	}
	return "", false
}

func TestNestedOnlyServerMismatchIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	addNode(t, ctx, pool, testNodeID, "nested-edge", time.Now().UTC().Add(-time.Hour), 30)
	if _, err := pool.Exec(ctx, `UPDATE nodes SET server_id=2 WHERE id=$1`, testNodeID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO notification_event_settings(event_key,enabled,severity,channels,thresholds) VALUES ('network.server_differs',true,'warn',ARRAY['email'],'{}')`); err != nil {
		t.Fatal(err)
	}
	agent := &agentapi.Postgres{Pool: pool, Hook: integrationAlertStore(t, pool)}
	start, ip, pinned := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC), "203.0.113.31", 2
	cases := []struct {
		name           string
		serverID       *int
		nested, events int
	}{
		{"nested-only mismatch", nil, 1, 1},
		{"nested-only matches pin", nil, 2, 0},
		{"scalar takes precedence", &pinned, 1, 0},
	}
	for i, c := range cases {
		result := testResult(fmt.Sprintf("31000000-0000-4000-8000-%012d", i+1), start.Add(time.Duration(i)*time.Hour), "ok", &ip, 100)
		nested := c.nested
		result.ServerID, result.Server.ID = c.serverID, &nested
		saveAlertResult(t, ctx, agent, result)
		if n := scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE node_id=$1 AND event_key='network.server_differs' AND trigger_result_id=$2 AND payload->>'expected'='2'`, testNodeID, result.ID); n != c.events {
			t.Fatalf("%s: server_differs events = %d, want %d", c.name, n, c.events)
		}
		if n := scalar(t, ctx, pool, `SELECT count(*) FROM results WHERE id=$1 AND server_id IS NOT DISTINCT FROM $2::integer AND (server->>'id')::integer=$3`, result.ID, c.serverID, c.nested); n != 1 {
			t.Fatalf("%s: stored server identity changed", c.name)
		}
	}
	if n := scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE node_id=$1 AND event_key='network.server_differs'`, testNodeID); n != 1 {
		t.Fatalf("server_differs events = %d, want 1", n)
	}
}

// configureLibreSpeed schedules LibreSpeed for the test node, making it a configured secondary engine.
const configureLibreSpeed = `INSERT INTO engine_schedules(node_id,engine) VALUES($1,'librespeed')`

type serverMismatchCase struct {
	name, engine string
	known        bool
	pinned       *int64
	nested       int
	expected     string // empty means no event
	scalar       bool   // report the observed server as scalar serverId instead of nested only
}

// checkServerMismatchCases saves each case twice, once directly and once with a prepared batch context,
// and counts network.server_differs events for that exact result.
func checkServerMismatchCases(t *testing.T, ctx context.Context, pool *pgxpool.Pool, store *alerts.Store, agent *agentapi.Postgres, prefix string, cases []serverMismatchCase) {
	t.Helper()
	ip, start := "203.0.113.32", time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	for i, c := range cases {
		for j, batch := range []bool{false, true} {
			n := i*2 + j + 1
			result := testResult(fmt.Sprintf("%s000000-0000-4000-8000-%012d", prefix, n), start.Add(time.Duration(n)*time.Minute), "ok", &ip, 100)
			nested := c.nested
			result.Engine, result.ServerID, result.Server.ID = c.engine, nil, &nested
			if c.scalar {
				result.ServerID = &nested
			}
			result.ServerSelectionKnown, result.PinnedServerID = c.known, c.pinned
			saveCtx := ctx
			if batch {
				prepared, err := store.PrepareResultBatch(ctx, testNodeID, []agentapi.Result{result})
				if err != nil {
					t.Fatal(err)
				}
				saveCtx = prepared
			}
			saveAlertResult(t, saveCtx, agent, result)
			want := 0
			if c.expected != "" {
				want = 1
			}
			if got := scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE event_key='network.server_differs' AND trigger_result_id=$1 AND ($2='' OR payload->>'expected'=$2)`, result.ID, c.expected); got != want {
				t.Fatalf("%s (batch=%t): server_differs events = %d, want %d", c.name, batch, got, want)
			}
		}
	}
}

func setupServerMismatchNode(t *testing.T, ctx context.Context, pool *pgxpool.Pool, statements ...string) (*alerts.Store, *agentapi.Postgres) {
	t.Helper()
	addNode(t, ctx, pool, testNodeID, "server-pin-edge", time.Now().UTC().Add(-time.Hour), 30)
	if _, err := pool.Exec(ctx, `INSERT INTO notification_event_settings(event_key,enabled,severity,channels,thresholds) VALUES ('network.server_differs',true,'warn',ARRAY['email'],'{}')`); err != nil {
		t.Fatalf("enable network.server_differs: %v", err)
	}
	for _, statement := range statements {
		if _, err := pool.Exec(ctx, statement, testNodeID); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	store := integrationAlertStore(t, pool)
	return store, &agentapi.Postgres{Pool: pool, Hook: store}
}

func TestServerMismatchUsesEnginePinIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	store, agent := setupServerMismatchNode(t, ctx, pool, `UPDATE nodes SET server_id=2 WHERE id=$1`, configureLibreSpeed)
	exec := func(statement string) {
		t.Helper()
		if _, err := pool.Exec(ctx, statement, testNodeID); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	// No engine rows: the primary engine keeps the legacy node pin and other engines have no pin.
	checkServerMismatchCases(t, ctx, pool, store, agent, "32", []serverMismatchCase{
		{name: "absent primary row differs from the node pin", engine: "ookla", nested: 1, expected: "2"},
		{name: "absent primary row matches the node pin", engine: "ookla", nested: 2},
		{name: "absent secondary row has no pin", engine: "librespeed", nested: 8},
	})
	// A configured secondary engine uses its own row. The primary engine always uses nodes.server_id, which every
	// owner write path keeps current; a diverged primary row is not an owner selection.
	exec(`INSERT INTO node_engine_servers(node_id,engine,pinned_server_id) VALUES($1,'librespeed',7),($1,'ookla',5)`)
	checkServerMismatchCases(t, ctx, pool, store, agent, "33", []serverMismatchCase{
		{name: "secondary matches its own pin", engine: "librespeed", nested: 7},
		{name: "secondary differs from its own pin", engine: "librespeed", nested: 8, expected: "7"},
		{name: "primary keeps the node pin over a diverged row", engine: "ookla", nested: 2},
		{name: "primary row pin is not the configured pin", engine: "ookla", nested: 5, expected: "2"},
	})
	// A NULL row pin is automatic selection for a configured secondary engine. For the primary engine it is what
	// discovery creates, and it does not clear the owner's node pin.
	exec(`UPDATE node_engine_servers SET pinned_server_id=NULL WHERE node_id=$1`)
	checkServerMismatchCases(t, ctx, pool, store, agent, "34", []serverMismatchCase{
		// Trust model: the reported engine is trusted like the reported server ID, so an active automatic secondary has no pin.
		{name: "explicit automatic secondary", engine: "librespeed", nested: 9},
		{name: "null primary row keeps the node pin", engine: "ookla", nested: 9, expected: "2"},
	})
	// An inactive schedule (schedule or node disabled, as agent config reports it) falls back to the node pin.
	exec(`UPDATE engine_schedules SET enabled=false WHERE node_id=$1 AND engine='librespeed'`)
	checkServerMismatchCases(t, ctx, pool, store, agent, "3d", []serverMismatchCase{
		{name: "disabled secondary without a pin uses the node pin", engine: "librespeed", nested: 9, scalar: true, expected: "2"},
	})
	exec(`UPDATE node_engine_servers SET pinned_server_id=7 WHERE node_id=$1 AND engine='librespeed'`)
	checkServerMismatchCases(t, ctx, pool, store, agent, "3e", []serverMismatchCase{
		{name: "disabled secondary with a pin uses the node pin", engine: "librespeed", nested: 7, scalar: true, expected: "2"},
	})
	exec(`UPDATE engine_schedules SET enabled=true WHERE node_id=$1 AND engine='librespeed'`)
	checkServerMismatchCases(t, ctx, pool, store, agent, "3f", []serverMismatchCase{
		{name: "enabled secondary matches its own pin", engine: "librespeed", nested: 7, scalar: true},
		{name: "enabled secondary differs from its own pin", engine: "librespeed", nested: 9, scalar: true, expected: "7"},
	})
	exec(`UPDATE nodes SET enabled=false WHERE id=$1`)
	checkServerMismatchCases(t, ctx, pool, store, agent, "4b", []serverMismatchCase{
		{name: "secondary of a disabled node uses the node pin", engine: "librespeed", nested: 7, scalar: true, expected: "2"},
	})
	exec(`UPDATE nodes SET enabled=true WHERE id=$1`)
	// An engine the node is not configured to run keeps the node-wide pin, as before engine pins existed.
	exec(`DELETE FROM engine_schedules WHERE node_id=$1 AND engine='librespeed'`)
	checkServerMismatchCases(t, ctx, pool, store, agent, "39", []serverMismatchCase{
		{name: "unconfigured secondary nested-only uses the node pin", engine: "librespeed", nested: 9, expected: "2"},
		{name: "unconfigured secondary scalar uses the node pin", engine: "librespeed", nested: 9, scalar: true, expected: "2"},
		{name: "unconfigured secondary matching the node pin", engine: "librespeed", nested: 2, scalar: true},
	})
}

func TestScalarServerMismatchIgnoresReportedSnapshotIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	store, agent := setupServerMismatchNode(t, ctx, pool, configureLibreSpeed,
		`UPDATE nodes SET server_id=2 WHERE id=$1`,
		`INSERT INTO node_engine_servers(node_id,engine,pinned_server_id) VALUES($1,'ookla',2),($1,'librespeed',3)`)
	exec := func(statement string) {
		t.Helper()
		if _, err := pool.Exec(ctx, statement, testNodeID); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	captured, claimed := int64(7), int64(9)
	checkServerMismatchCases(t, ctx, pool, store, agent, "36", []serverMismatchCase{
		{name: "scalar known automatic snapshot still alerts", engine: "ookla", known: true, nested: 9, scalar: true, expected: "2"},
		{name: "scalar snapshot pin equal to the observation still alerts", engine: "ookla", known: true, pinned: &claimed, nested: 9, scalar: true, expected: "2"},
		{name: "scalar matching Center pin does not alert despite a differing snapshot", engine: "ookla", known: true, pinned: &captured, nested: 2, scalar: true},
		{name: "scalar secondary uses its own row, not the node pin", engine: "librespeed", known: true, pinned: &claimed, nested: 9, scalar: true, expected: "3"},
		{name: "scalar secondary matching its own row does not alert", engine: "librespeed", known: true, pinned: &captured, nested: 3, scalar: true},
	})
	// NULL rows: automatic selection for the configured secondary engine, not an owner choice for the primary.
	exec(`UPDATE node_engine_servers SET pinned_server_id=NULL WHERE node_id=$1`)
	checkServerMismatchCases(t, ctx, pool, store, agent, "37", []serverMismatchCase{
		{name: "scalar null primary row keeps the node pin", engine: "ookla", known: true, pinned: &claimed, nested: 9, scalar: true, expected: "2"},
		{name: "scalar explicit automatic secondary does not alert", engine: "librespeed", known: true, nested: 9, scalar: true},
	})
	// Without rows only the primary engine falls back to the node pin; the secondary has none.
	exec(`DELETE FROM node_engine_servers WHERE node_id=$1`)
	checkServerMismatchCases(t, ctx, pool, store, agent, "38", []serverMismatchCase{
		{name: "scalar primary without a row uses the node pin", engine: "ookla", known: true, nested: 9, scalar: true, expected: "2"},
		{name: "scalar secondary without a row has no pin", engine: "librespeed", known: true, pinned: &captured, nested: 9, scalar: true},
	})
}

// TestServerMismatchIgnoresMeasurementSnapshotIntegration corrects the earlier snapshot-authority expectations:
// the captured selection stays in result history but never decides network.server_differs.
func TestServerMismatchIgnoresMeasurementSnapshotIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	store, agent := setupServerMismatchNode(t, ctx, pool, configureLibreSpeed, `UPDATE nodes SET server_id=2 WHERE id=$1`,
		`INSERT INTO node_engine_servers(node_id,engine,pinned_server_id) VALUES($1,'ookla',2),($1,'librespeed',3)`)
	captured := int64(7)
	checkServerMismatchCases(t, ctx, pool, store, agent, "35", []serverMismatchCase{
		{name: "captured pin equal to the observation does not suppress", engine: "ookla", known: true, pinned: &captured, nested: 7, expected: "2"},
		{name: "captured pin differs: Center pin is expected", engine: "ookla", known: true, pinned: &captured, nested: 9, expected: "2"},
		{name: "captured automatic selection does not suppress", engine: "ookla", known: true, nested: 9, expected: "2"},
		{name: "captured pin cannot fabricate when Center matches", engine: "ookla", known: true, pinned: &captured, nested: 2},
		{name: "captured secondary pin does not suppress", engine: "librespeed", known: true, pinned: &captured, nested: 7, expected: "3"},
		{name: "captured secondary automatic does not suppress", engine: "librespeed", known: true, nested: 8, expected: "3"},
		{name: "captured secondary pin cannot fabricate when Center matches", engine: "librespeed", known: true, pinned: &captured, nested: 3},
	})
	if n := scalar(t, ctx, pool, `SELECT count(*) FROM results WHERE id::text LIKE '35000000-%' AND server_selection_known AND pinned_server_id_at_test=7`); n != 10 {
		t.Fatalf("captured snapshot history rows = %d, want 10", n)
	}
	if _, err := pool.Exec(ctx, `UPDATE node_engine_servers SET pinned_server_id=NULL WHERE node_id=$1 AND engine='librespeed'`, testNodeID); err != nil {
		t.Fatal(err)
	}
	checkServerMismatchCases(t, ctx, pool, store, agent, "3a", []serverMismatchCase{
		{name: "captured pin cannot fabricate under Center automatic selection", engine: "librespeed", known: true, pinned: &captured, nested: 8},
	})
}

func TestServerMismatchReadsPinInsideResultTransactionIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	store, agent := setupServerMismatchNode(t, ctx, pool)
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, statement, append([]any{testNodeID}, args...)...); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	ip, start := "203.0.113.33", time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)
	for i, c := range []struct {
		name           string
		scalar         bool
		observed, want int
	}{
		{"nested-only matches the edited pin", false, 9, 0},
		{"nested-only differs from the edited pin", false, 2, 1},
		{"scalar matches the edited pin", true, 9, 0},
		{"scalar differs from the edited pin", true, 2, 1},
	} {
		exec(`UPDATE nodes SET server_id=2 WHERE id=$1`)
		result := testResult(fmt.Sprintf("3b000000-0000-4000-8000-%012d", i+1), start.Add(time.Duration(i)*time.Minute), "ok", &ip, 100)
		observed := c.observed
		result.ServerID, result.Server.ID = nil, &observed
		if c.scalar {
			result.ServerID = &observed
		}
		prepared, err := store.PrepareResultBatch(ctx, testNodeID, []agentapi.Result{result})
		if err != nil {
			t.Fatal(err)
		}
		// The owner changes the primary pin after batch preparation and before the locked result transaction.
		exec(`UPDATE nodes SET server_id=$2 WHERE id=$1`, 9)
		saveAlertResult(t, prepared, agent, result)
		if got := scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE event_key='network.server_differs' AND trigger_result_id=$1`, result.ID); got != c.want {
			t.Fatalf("%s: server_differs events = %d, want %d", c.name, got, c.want)
		}
		if got := scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE event_key='network.server_differs' AND trigger_result_id=$1 AND payload->>'expected'='9'`, result.ID); got != c.want {
			t.Fatalf("%s: events against the edited pin = %d, want %d", c.name, got, c.want)
		}
	}
}

func TestOversizedNestedServerUsesCatalogMatchIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	_, agent := setupServerMismatchNode(t, ctx, pool, `UPDATE nodes SET server_id=51 WHERE id=$1`,
		`INSERT INTO node_engine_servers(node_id,engine,servers,refreshed_at) VALUES($1,'ookla','[{"id":52,"name":"A","host":"fixture.example","endpoint":"https://fixture.example/a"},{"id":53,"name":"B","host":"fixture.example","endpoint":"https://fixture.example/b"},{"id":2147483648,"name":"Legacy","host":"oversized.example"}]'::jsonb,now())`)
	ip, start := "203.0.113.35", time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	for i, c := range []struct {
		name, endpoint string
		events         int
	}{
		{"unique endpoint match differs from the pin", "https://fixture.example/a", 1},
		{"ambiguous host match is not compared", "", 0},
	} {
		result := testResult(fmt.Sprintf("4a000000-0000-4000-8000-%012d", i+1), start.Add(time.Duration(i)*time.Minute), "ok", &ip, 100)
		oversized := 2147483648
		result.ServerID, result.Server.ID, result.Server.Endpoint = nil, &oversized, c.endpoint
		saveAlertResult(t, ctx, agent, result)
		if duplicate, err := agent.SaveResult(ctx, testNodeID, result); err != nil || !duplicate {
			t.Fatalf("%s: identical retry duplicate=%t err=%v", c.name, duplicate, err)
		}
		if got := scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE event_key='network.server_differs' AND trigger_result_id=$1 AND payload->>'expected'='51'`, result.ID); got != c.events {
			t.Fatalf("%s: server_differs events after retry = %d, want %d", c.name, got, c.events)
		}
		if got := scalar(t, ctx, pool, `SELECT count(*) FROM results WHERE id=$1 AND server_id IS NULL AND (server->>'id')::bigint=2147483648`, result.ID); got != 1 {
			t.Fatalf("%s: stored server identity changed", c.name)
		}
	}
	// A legacy or manual catalog entry outside the signed int32 range never becomes a stored or compared server ID.
	legacy := testResult("4a000000-0000-4000-8000-000000000009", start.Add(5*time.Minute), "ok", &ip, 100)
	legacy.ServerID, legacy.Server.ID, legacy.Server.Host, legacy.Server.Endpoint = nil, nil, "oversized.example", ""
	saveAlertResult(t, ctx, agent, legacy)
	if duplicate, err := agent.SaveResult(ctx, testNodeID, legacy); err != nil || !duplicate {
		t.Fatalf("out-of-range catalog ID: identical retry duplicate=%t err=%v", duplicate, err)
	}
	if got := scalar(t, ctx, pool, `SELECT count(*) FROM results WHERE id=$1 AND server_id IS NULL AND server->'id' IS NULL`, legacy.ID); got != 1 {
		t.Fatal("an out-of-range catalog ID was stored")
	}
	if got := scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE event_key='network.server_differs' AND trigger_result_id=$1`, legacy.ID); got != 0 {
		t.Fatalf("an out-of-range catalog ID was compared: %d events", got)
	}
}

func TestWhitespaceHostNestedOnlyIsComparedIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	store, agent := setupServerMismatchNode(t, ctx, pool, `UPDATE nodes SET server_id=51 WHERE id=$1`,
		`INSERT INTO node_engine_servers(node_id,engine,servers,refreshed_at) VALUES($1,'ookla','[{"id":52,"name":"A","host":"fixture.example","endpoint":"https://fixture.example/a"},{"id":53,"name":"Space","host":" "},{"id":54,"name":"Tab","host":"\t"}]'::jsonb,now())`)
	ip, start := "203.0.113.37", time.Date(2026, 11, 9, 10, 0, 0, 0, time.UTC)
	for i, c := range []struct {
		name, host, endpoint string
		nested, events       int
	}{
		{"whitespace host with endpoint, in-range ID", " \t", "https://fixture.example/a", 52, 1},
		{"whitespace host with endpoint, oversized ID uses the endpoint match", " \t", "https://fixture.example/a", 2147483648, 1},
		{"space host without endpoint, in-range ID", " ", "", 52, 1},
		{"space host without endpoint, oversized ID uses the host match", " ", "", 2147483648, 1},
		{"tab host without endpoint, in-range ID", "\t", "", 52, 1},
		{"tab host without endpoint, oversized ID uses the host match", "\t", "", 2147483648, 1},
		{"empty host stays uncompared", "", "", 52, 0},
	} {
		for j, batch := range []bool{false, true} {
			result := testResult(fmt.Sprintf("4c000000-0000-4000-8000-%012d", i*2+j+1), start.Add(time.Duration(i*2+j)*time.Minute), "ok", &ip, 100)
			nested := c.nested
			result.ServerID, result.Server.ID, result.Server.Host, result.Server.Endpoint = nil, &nested, c.host, c.endpoint
			saveCtx := ctx
			if batch {
				prepared, err := store.PrepareResultBatch(ctx, testNodeID, []agentapi.Result{result})
				if err != nil {
					t.Fatal(err)
				}
				saveCtx = prepared
			}
			saveAlertResult(t, saveCtx, agent, result)
			if duplicate, err := agent.SaveResult(ctx, testNodeID, result); err != nil || !duplicate {
				t.Fatalf("%s (batch=%t): identical retry duplicate=%t err=%v", c.name, batch, duplicate, err)
			}
			if got := scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE event_key='network.server_differs' AND trigger_result_id=$1 AND payload->>'expected'='51' AND payload->>'server'='Fixture'`, result.ID); got != c.events {
				t.Fatalf("%s (batch=%t): server_differs events = %d, want %d", c.name, batch, got, c.events)
			}
			if got := scalar(t, ctx, pool, `SELECT count(*) FROM results WHERE id=$1 AND server_id IS NULL AND (server->>'id')::bigint=$2 AND COALESCE(server->>'host','')=$3`, result.ID, int64(nested), c.host); got != 1 {
				t.Fatalf("%s (batch=%t): stored server identity changed", c.name, batch)
			}
		}
	}
	if got := scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE event_key='network.server_differs' AND trigger_result_id::text LIKE '4c000000-%'`); got != 12 {
		t.Fatalf("server_differs events for whitespace hosts = %d, want 12 (6 compared cases, direct and batch)", got)
	}
}

// rollbackPreflightSQL must match the rollback-preflight block in docs/api.md exactly.
const rollbackPreflightSQL = `-- rollback-preflight: hosted nested-only results whose serverId only this version projects
SELECT count(*) FROM results
WHERE server_id IS NULL
  AND jsonb_typeof(server) = 'object'
  AND jsonb_typeof(server->'host') = 'string' AND server->>'host' <> ''
  AND CASE WHEN jsonb_typeof(server->'id') = 'number'
      THEN (server->'id')::numeric BETWEEN 1 AND 2147483647
           AND (server->'id')::numeric = trunc((server->'id')::numeric)
      ELSE false END;`

func TestRollbackPreflightDocumentedQueryIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	addNode(t, ctx, pool, testNodeID, "preflight-edge", time.Now().UTC().Add(-time.Hour), 30)
	path, err := filepath.Abs("../../../docs/api.md")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(doc), "```sql\n"+rollbackPreflightSQL+"\n```") {
		t.Fatal("docs/api.md does not contain the exact rollback-preflight SQL")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO results (id,node_id,ts,status,error,server_id,server,threads,raw)
		SELECT gen_random_uuid(), $1, now(), 'failed', 'fixture', v.scalar, v.server::jsonb, 1, '{}'
		FROM (VALUES (NULL::integer,'{"id":5,"host":"h"}'),(NULL,'{"id":5.0,"host":"h"}'),(NULL,'{"id":2147483647,"host":"h"}'),
			(NULL,'{"id":2147483648,"host":"h"}'),(NULL,'{"id":1.5,"host":"h"}'),(NULL,'{"id":"5","host":"h"}'),(NULL,'{"id":0,"host":"h"}'),
			(NULL,'{"id":5,"host":" "}'),(NULL,'{"id":5}'),(NULL,'{"id":5,"host":" ","endpoint":"https://e.example/x"}'),(NULL,'{"id":5,"host":"\u000b"}'),(NULL,'{"id":5,"host":"","endpoint":"https://e.example/x"}'),(NULL,'{"id":5,"host":" h "}'),(NULL,'{"id":5,"host":"\u00a0"}'),(NULL,'{"id":5,"host":"\t"}'),(NULL,NULL),(5,'{"id":5,"host":"h"}')) v(scalar,server)`, testNodeID); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := pool.QueryRow(ctx, rollbackPreflightSQL).Scan(&count); err != nil || count != 9 {
		t.Fatalf("documented preflight count = %d err=%v, want 9 (5, 5.0, 2147483647, space, space with endpoint, vertical tab, padded, NBSP, tab)", count, err)
	}
}

func TestServerMismatchTreatsSubmittedAndEnrichedIDsAlikeIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	// Discovery created the primary catalog row with a NULL pin; the owner's node pin stays 51.
	store, agent := setupServerMismatchNode(t, ctx, pool, `UPDATE nodes SET server_id=51 WHERE id=$1`,
		`INSERT INTO node_engine_servers(node_id,engine,servers,refreshed_at) VALUES($1,'ookla','[{"id":52,"name":"Fixture","host":"fixture.example"}]'::jsonb,now())`)
	ip, start := "203.0.113.34", time.Date(2026, 11, 7, 10, 0, 0, 0, time.UTC)
	for i, c := range []struct {
		name         string
		scalar       bool
		nested       bool
		storedScalar any
	}{
		{"enriched from the unique catalog match", false, false, 52},
		{"submitted scalar", true, true, 52},
		{"submitted nested only", false, true, nil},
	} {
		for j, batch := range []bool{false, true} {
			n := i*2 + j + 1
			result := testResult(fmt.Sprintf("3c000000-0000-4000-8000-%012d", n), start.Add(time.Duration(n)*time.Minute), "ok", &ip, 100)
			id := 52
			result.ServerID, result.Server.ID, result.ServerSelectionKnown = nil, nil, true // reported automatic selection
			if c.nested {
				result.Server.ID = &id
			}
			if c.scalar {
				result.ServerID = &id
			}
			saveCtx := ctx
			if batch {
				prepared, err := store.PrepareResultBatch(ctx, testNodeID, []agentapi.Result{result})
				if err != nil {
					t.Fatal(err)
				}
				saveCtx = prepared
			}
			saveAlertResult(t, saveCtx, agent, result)
			if got := scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE event_key='network.server_differs' AND trigger_result_id=$1 AND payload->>'expected'='51'`, result.ID); got != 1 {
				t.Fatalf("%s (batch=%t): server_differs events = %d, want 1", c.name, batch, got)
			}
			if got := scalar(t, ctx, pool, `SELECT count(*) FROM results WHERE id=$1 AND server_id IS NOT DISTINCT FROM $2::integer AND (server->>'id')::integer=52`, result.ID, c.storedScalar); got != 1 {
				t.Fatalf("%s (batch=%t): stored identity changed", c.name, batch)
			}
		}
	}
}

// TestPreviewAcknowledgeSingleSnapshotIntegration: a matching event committed while a preview runs must not split its
// count from its IDs. Store.Now runs once per unpinned preview (between the count and ID reads before the fix), so an
// insert there lands mid-preview; each preview must describe one snapshot, before or after that insert.
func TestPreviewAcknowledgeSingleSnapshotIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	store := integrationAlertStore(t, pool)
	const nodeID = "22530000-0000-4000-8000-000000000000"
	asOf := time.Date(2026, time.January, 15, 12, 0, 0, 0, time.UTC)
	addNode(t, ctx, pool, nodeID, "JOOST-225 snapshot fixture", asOf.AddDate(-1, 0, 0), 60)
	fixture := []ackFixtureEvent{
		{id: "22530000-0000-4000-8000-000000000001", ts: asOf, ongoing: true},
		{id: "22530000-0000-4000-8000-000000000002", ts: asOf.Add(-time.Minute)},
		{id: "22530000-0000-4000-8000-000000000003", ts: asOf.Add(-time.Minute), ongoing: true, acked: true},
		{id: "22530000-0000-4000-8000-000000000004", ts: asOf.Add(-2 * time.Minute), ongoing: true},
	}
	insertAckFixture(t, ctx, pool, nodeID, fixture)
	// Older than every fixture event, so it sorts last and cannot move the pinned instant.
	late := ackFixtureEvent{id: "22530000-0000-4000-8000-000000000005", ts: asOf.Add(-time.Hour), ongoing: true}
	before := fixtureIDs(fixture, "", "true")
	after := append(slices.Clone(before), late.id)
	inserted := false
	store.Now = func() time.Time {
		if !inserted {
			inserted = true
			insertAckFixture(t, ctx, pool, nodeID, []ackFixtureEvent{late})
		}
		return asOf
	}
	filter := alerts.EventFilter{State: "all", NodeID: nodeID}
	wantAsOf := asOf.Format(time.RFC3339Nano)
	// The racing preview may see either snapshot; the next one must see the insert.
	for i, snapshots := range [][][]string{{before, after}, {after}} {
		preview, err := store.PreviewAcknowledge(ctx, filter)
		if err != nil {
			t.Fatalf("preview %d: %v", i+1, err)
		}
		if preview.Total != len(preview.IDs) || preview.Truncated || preview.AsOf != wantAsOf {
			t.Fatalf("preview %d count and IDs disagree: total=%d ids=%v truncated=%v asOf=%s want asOf=%s",
				i+1, preview.Total, preview.IDs, preview.Truncated, preview.AsOf, wantAsOf)
		}
		if !slices.ContainsFunc(snapshots, func(ids []string) bool { return slices.Equal(ids, preview.IDs) }) {
			t.Fatalf("preview %d ids=%v, want one of %v", i+1, preview.IDs, snapshots)
		}
	}
	if !inserted {
		t.Fatal("Store.Now never ran, so the mid-preview insert was not exercised")
	}
}
