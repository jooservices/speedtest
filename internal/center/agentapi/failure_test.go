package agentapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jooservices/speedtest/internal/center/release"
)

// queryRowsDB answers each QueryRow with the next row, so a test can fail a later query only.
type queryRowsDB struct {
	Database
	rows []pgx.Row
	next *int
}

func (d queryRowsDB) QueryRow(context.Context, string, ...any) pgx.Row {
	row := d.rows[*d.next]
	*d.next++
	return row
}

func configRow(settings string) testRow {
	return testRow{values: []any{"node", "edge", float64(300), float64(100), 4, (*int)(nil), "", (*string)(nil), false, int64(1), 30, 0, true, int64(1), []byte(settings), "ookla", []byte(`[]`)}}
}

func TestConfigFailuresCarryTheirStage(t *testing.T) {
	cause := errors.New("database unavailable")
	next := 0
	cases := []struct {
		name  string
		store *Postgres
		stage string
	}{
		{"query", &Postgres{Pool: testDB{row: testRow{err: cause}}}, StageConfigQuery},
		{"decode", &Postgres{Pool: testDB{row: configRow(`not JSON`)}}, StageConfigDecode},
		{"release lookup", &Postgres{Releases: new(release.Catalog), Pool: queryRowsDB{rows: []pgx.Row{configRow(`{}`), testRow{err: cause}}, next: &next}}, StageReleaseLookup},
	}
	for _, c := range cases {
		_, err := c.store.Config(t.Context(), "node")
		var staged *StageError
		if !errors.As(err, &staged) || staged.Stage != c.stage || !strings.HasPrefix(staged.Error(), c.stage+": ") {
			t.Fatalf("%s: err = %v", c.name, err)
		}
	}
	if _, err := cases[0].store.Config(t.Context(), "node"); !errors.Is(err, cause) {
		t.Fatal("the stage hides the cause from errors.Is")
	}
	missing := &Postgres{Pool: testDB{row: testRow{err: pgx.ErrNoRows}}}
	if _, err := missing.Config(t.Context(), "node"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing node: %v", err)
	}
}

// failureStore returns its configured errors; Config falls back to the request context's error.
type failureStore struct {
	config    map[string]any
	configErr error
	storeErr  error
}

func (s failureStore) SaveResult(context.Context, string, Result) (bool, error) {
	return false, s.storeErr
}
func (s failureStore) Config(ctx context.Context, _ string) (map[string]any, error) {
	if s.configErr != nil {
		return nil, s.configErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.config, nil
}
func (s failureStore) Heartbeat(context.Context, string, Heartbeat) (time.Time, error) {
	return time.Time{}, s.storeErr
}
func (s failureStore) Commands(context.Context, string) ([]Command, error) { return nil, s.storeErr }
func (s failureStore) Ack(context.Context, string, string, Ack) (Command, error) {
	return Command{}, s.storeErr
}

func caseContext(mode string) (context.Context, context.CancelFunc) {
	switch mode {
	case "canceled":
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx, cancel
	case "expired":
		return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	default:
		return context.WithCancel(context.Background())
	}
}

func serveNoted(store Store, req *http.Request) (int, string) {
	var noted []string
	req = req.WithContext(WithFailureObserver(req.Context(), func(stage, reason string) { noted = append(noted, stage+"/"+reason) }))
	w := httptest.NewRecorder()
	Handler{Store: store}.ServeNode(w, req, "node", "")
	return w.Code, strings.Join(noted, ",")
}

func TestHandlerNotesServerFailureStageAndReason(t *testing.T) {
	cases := []struct {
		name, mode, path, noted string
		store                   Store
		status                  int
	}{
		{"staged store failure", "", "/api/agent/config", "config_decode/dependency", failureStore{configErr: atStage(StageConfigDecode, errors.New("bad settings"))}, 500},
		{"encoding", "", "/api/agent/config", "encode/encoding", failureStore{config: map[string]any{"bad": make(chan int)}}, 500},
		{"canceled error", "canceled", "/api/agent/config", "store/canceled", failureStore{}, 500},
		{"canceled request", "canceled", "/api/agent/config", "store/canceled", failureStore{configErr: errors.New("conn closed")}, 500},
		{"expired request", "expired", "/api/agent/config", "store/deadline", failureStore{}, 500},
		{"generic dependency", "", "/api/agent/commands", "store/dependency", failureStore{storeErr: errors.New("pool closed")}, 500},
		{"not found is not a server failure", "", "/api/agent/config", "", failureStore{configErr: ErrNotFound}, 404},
	}
	for _, c := range cases {
		ctx, cancel := caseContext(c.mode)
		status, noted := serveNoted(c.store, httptest.NewRequest(http.MethodGet, c.path, nil).WithContext(ctx))
		cancel()
		if status != c.status || noted != c.noted {
			t.Fatalf("%s: status=%d noted=%q, want %d %q", c.name, status, noted, c.status, c.noted)
		}
	}
	// Without an observer nothing is recorded and nothing fails.
	NoteError(context.Background(), StageStore, errors.New("no observer"))
}
