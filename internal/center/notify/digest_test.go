package notify

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jooservices/speedtest/internal/center/settings"
)

func TestAC1DigestTelegramChunksPreserveEscapedUnicodeWithinProviderBound(t *testing.T) {
	for name, summary := range map[string]string{
		"node lines":              strings.Repeat("界&😀<>\"x\n", 700),
		"very long line":          strings.Repeat("😀&", 2000),
		"prefix before long line": "prefix\n" + strings.Repeat("😀&", 2000),
	} {
		t.Run(name, func(t *testing.T) {
			chunks := splitDigestTelegramSummary(summary)
			if len(chunks) < 2 {
				t.Fatalf("chunk count = %d, want multiple chunks", len(chunks))
			}
			if got := strings.Join(chunks, ""); got != summary {
				t.Fatal("joining Telegram chunks did not restore the original summary")
			}
			for index, chunk := range chunks {
				if units := telegramEscapedTextUnits(chunk); units > maxDigestChunkTextUnits {
					t.Errorf("chunk %d has %d escaped UTF-16 units, want at most %d", index+1, units, maxDigestChunkTextUnits)
				}
			}
		})
	}
	if got := telegramEscapedTextUnits("&<>\"😀"); got != 21 {
		t.Errorf("escaped UTF-16 units = %d, want 21", got)
	}
}

func TestAC1DigestTelegramChunksRepresentEmptySummary(t *testing.T) {
	chunks := splitDigestTelegramSummary("")
	if len(chunks) != 1 || chunks[0] != "" {
		t.Fatalf("empty summary chunks = %#v, want one empty part", chunks)
	}
}

// Capture event and outbox writes together so tests can check exactly which
// payload would reach each destination, without sending or committing anything.
type publicationTx struct {
	pgx.Tx
	db              *memEventDB
	events          []publishedEvent
	failWrite       string
	source          string
	escalated, last *time.Time
}

type publishedEvent struct {
	id, key  string
	data     map[string]string
	channels []string
}

func (tx *publicationTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return tx.db.Query(ctx, sql, args...)
}

type notificationTimeRow struct{ at *time.Time }

func (r notificationTimeRow) Scan(dest ...any) error {
	*dest[0].(**time.Time) = r.at
	return nil
}

func (tx *publicationTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	switch {
	case strings.Contains(sql, "SELECT max(e.ts)"):
		return notificationTimeRow{tx.last}
	case strings.Contains(sql, "SELECT COALESCE(event_key"):
		return memRow{vals: []any{tx.source, "node-id"}}
	case strings.Contains(sql, "SELECT escalated_at"):
		return notificationTimeRow{tx.escalated}
	case strings.Contains(sql, "SELECT name FROM nodes"):
		return memRow{vals: []any{"Router"}}
	default:
		return tx.db.QueryRow(ctx, sql, args...)
	}
}

var errPublicationWrite = errors.New("publication write failed")

func (tx *publicationTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if tx.failWrite != "" && strings.Contains(sql, tx.failWrite) {
		return pgconn.CommandTag{}, errPublicationWrite
	}
	switch {
	case strings.Contains(sql, "INSERT INTO alert_events"):
		event := publishedEvent{id: args[0].(string), key: args[6].(string)}
		if err := json.Unmarshal(args[7].([]byte), &event.data); err != nil {
			return pgconn.CommandTag{}, err
		}
		tx.events = append(tx.events, event)
	case strings.Contains(sql, "INSERT INTO alert_notification_outbox"):
		event := &tx.events[len(tx.events)-1]
		if event.id != args[0] || event.channels != nil {
			return pgconn.CommandTag{}, errors.New("outbox must reference a new event")
		}
		event.channels = args[1].([]string)
	case strings.Contains(sql, "UPDATE notification_deliveries SET escalated_at"):
		tx.escalated = new(args[1].(time.Time))
	default:
		return pgconn.CommandTag{}, errors.New("unexpected publication write")
	}
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func publicationFixture() (*Store, *publicationTx) {
	view := settings.Settings{}
	view.Notify.Email = settings.ChannelConfig{On: true, To: "fixture@example.test"}
	view.Notify.Telegram = settings.ChannelConfig{On: true, To: "10001"}
	return &Store{Settings: digestPreferencesFixture{view: view, secret: "private-marker"},
		Now: func() time.Time { return time.Date(2026, 1, 2, 23, 0, 0, 0, time.UTC) }}, &publicationTx{db: newMemEventDB()}
}

func TestDeliveryDigestQueuesAllPartsAndOnlyOneFullEmail(t *testing.T) {
	store, tx := publicationFixture()
	summary := strings.Repeat("Router <> 😀&\n", 700)
	payload := map[string]string{"summary": summary}
	err := store.PublishDigestEventTx(t.Context(), tx, "digest.weekly", func(view settings.Settings) (map[string]string, bool, error) {
		if !view.Notify.Email.On || !view.Notify.Telegram.On {
			t.Fatal("builder did not receive eligible settings")
		}
		return payload, true, nil
	})
	if err != nil || len(tx.events) < 2 {
		t.Fatalf("events=%d err=%v", len(tx.events), err)
	}
	if len(payload) != 1 || payload["summary"] != summary {
		t.Fatal("builder payload mutated")
	}
	var joined strings.Builder
	for i, event := range tx.events {
		checkDigestPart(t, event, i, len(tx.events), summary)
		joined.WriteString(event.data["telegram_summary"])
	}
	if joined.String() != summary {
		t.Fatal("outbox lost or reordered digest text")
	}
}

func checkDigestPart(t *testing.T, event publishedEvent, i, total int, summary string) {
	t.Helper()
	data := event.data
	part := data["telegram_summary"]
	wantChannels := []string{"telegram"}
	wantSummary := part
	if i == 0 {
		wantChannels = append(wantChannels, "email")
		wantSummary = summary
	}
	if event.key != "digest.weekly" || !slices.Equal(event.channels, wantChannels) || data["summary"] != wantSummary {
		t.Fatalf("part %d key=%s channels=%v, full summary must only reach the first email", i+1, event.key, event.channels)
	}
	if data["telegram_part"] != strconv.Itoa(i+1) || data["telegram_parts"] != strconv.Itoa(total) || telegramEscapedTextUnits(part) > maxDigestChunkTextUnits {
		t.Errorf("invalid numbering or size at part %d", i+1)
	}
	if strings.Contains(string(marshalEventPayload(data)), "private-marker") {
		t.Error("settings secret leaked into outbox payload")
	}
}

func TestDeliveryDigestQuietHoursAndEmailOnly(t *testing.T) {
	for _, tc := range []struct {
		name, start, end string
		channels, want   []string
	}{
		{"overnight maintenance", "22:00", "07:00", []string{"email", "telegram"}, nil},
		{"email only", "", "", []string{"slack", "email"}, []string{"email"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, tx := publicationFixture()
			tx.db.settings["digest.daily"] = eventOverride{Present: true, Enabled: true, Severity: "info", Channels: tc.channels, MaintenanceStart: tc.start, MaintenanceEnd: tc.end, MaintenanceTimezone: "UTC"}
			summary := strings.Repeat("x", 2*maxDigestChunkTextUnits)
			err := store.PublishDigestEventTx(t.Context(), tx, "digest.daily", func(settings.Settings) (map[string]string, bool, error) {
				return map[string]string{"summary": summary}, true, nil
			})
			if err != nil || len(tx.events) != 1 {
				t.Fatalf("events=%d err=%v", len(tx.events), err)
			}
			got := tx.events[0]
			if !slices.Equal(got.channels, tc.want) || got.data["summary"] != summary || got.data["telegram_part"] != "" {
				t.Errorf("digest channels=%v, want %v and unsplit summary", got.channels, tc.want)
			}
		})
	}
}

func TestDeliveryDigestSkippedOrFailedBeforePublication(t *testing.T) {
	failure := errors.New("digest unavailable")
	for _, tc := range []struct {
		name              string
		disabled          bool
		prefs             *digestPreferencesFixture
		build             bool
		buildErr, wantErr error
	}{
		{name: "disabled", disabled: true},
		{name: "unconfigured", prefs: &digestPreferencesFixture{}},
		{name: "settings read failed", prefs: &digestPreferencesFixture{err: failure}, wantErr: failure},
		{name: "missing builder", wantErr: ErrInvalidEvent},
		{name: "no data", build: true},
		{name: "builder failed", build: true, buildErr: failure, wantErr: failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, tx := publicationFixture()
			if tc.disabled {
				tx.db.settings["digest.daily"] = eventOverride{Present: true, Enabled: false}
			}
			if tc.prefs != nil {
				store.Settings = *tc.prefs
			}
			var build func(settings.Settings) (map[string]string, bool, error)
			called := false
			if tc.build {
				build = func(settings.Settings) (map[string]string, bool, error) {
					called = true
					return nil, false, tc.buildErr
				}
			}
			err := store.PublishDigestEventTx(t.Context(), tx, "digest.daily", build)
			if !errors.Is(err, tc.wantErr) || called != tc.build || len(tx.events) != 0 {
				t.Errorf("err=%v builder=%t events=%d", err, called, len(tx.events))
			}
		})
	}
}

func TestDeliveryDigestWriteFailureStopsSubsequentParts(t *testing.T) {
	for _, table := range []string{"alert_events", "alert_notification_outbox"} {
		t.Run(table, func(t *testing.T) {
			store, tx := publicationFixture()
			tx.failWrite = table
			err := store.PublishDigestEventTx(t.Context(), tx, "digest.daily", func(settings.Settings) (map[string]string, bool, error) {
				return map[string]string{"summary": strings.Repeat("x", 2*maxDigestChunkTextUnits)}, true, nil
			})
			if !errors.Is(err, errPublicationWrite) || len(tx.events) > 1 {
				t.Fatalf("err=%v events=%d, want first failed write returned for rollback", err, len(tx.events))
			}
		})
	}
}
