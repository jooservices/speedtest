package ownerapi

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type beginFailDB struct{ err error }

func (d beginFailDB) Begin(context.Context) (pgx.Tx, error) { return nil, d.err }
func (d beginFailDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, d.err
}
func (d beginFailDB) QueryRow(context.Context, string, ...any) pgx.Row { return nil }

func TestReplaceEnginesBeginFailure(t *testing.T) {
	boom := errors.New("begin failed")
	_, _, err := (&Store{DB: beginFailDB{err: boom}}).ReplaceSchedule(context.Background(), "00000000-0000-4000-8000-000000000001", ScheduleInput{Engines: []EngineSchedule{{Engine: "ookla", Interval: 60}}}, "tag")
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
}

func TestValidateEngineSchedules(t *testing.T) {
	for _, input := range [][]EngineSchedule{nil, {{Engine: "bad"}}, {{Engine: "speedtestcli"}}, {{Engine: "cloudflare"}}, {{Engine: "ookla"}, {Engine: "ookla"}}, {{Engine: "ookla"}, {Engine: "librespeed"}, {Engine: "ookla"}}, {{Engine: "ookla", Interval: 4}}, {{Engine: "ookla", Interval: 1441}}, {{Engine: "ookla", Offset: -1}}, {{Engine: "ookla", Offset: 1440}}} {
		if validateEngines(input) == nil {
			t.Fatal("accepted", input)
		}
	}
	input := []EngineSchedule{{Engine: "ookla", Interval: 5, Offset: 9}, {Engine: "librespeed"}}
	if err := validateEngines(input); err != nil || input[0].Offset != 4 || input[1].Interval != 60 {
		t.Fatal(input, err)
	}
}

func TestResultEngineFilters(t *testing.T) {
	for _, engine := range []string{"", "ookla", "librespeed"} {
		sql, args, ok := (ResultFilter{Engine: engine}).where()
		if !ok || sql == "" || engine != "" && (len(args) != 1 || args[0] != engine) {
			t.Fatal(sql, args, ok)
		}
	}
	if sql, args, ok := (ResultFilter{AllEngines: true}).where(); !ok || sql != "" || len(args) != 0 {
		t.Fatal(sql, args, ok)
	}
}

// An error at any point in an explicit switch must be returned to the
// transaction owner. A partial write cannot be reported as a saved schedule.
type scheduleWriteFailure struct {
	pgx.Tx
	calls, failAt int
	err           error
}

func (f *scheduleWriteFailure) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	f.calls++
	if f.calls == f.failAt {
		return pgconn.CommandTag{}, f.err
	}
	return pgconn.NewCommandTag("UPDATE 1"), nil
}
func (f *scheduleWriteFailure) PublishEventTx(context.Context, pgx.Tx, string, string, map[string]string) error {
	return f.err
}

func TestAC1PrimarySwitchErrors(t *testing.T) {
	boom := errors.New("write failed")
	store := &Store{}
	input := ScheduleInput{Engines: []EngineSchedule{{Engine: "librespeed", Enabled: true, Interval: 30}}}
	rows := []scheduleRow{{Engine: "ookla", Primary: true, Installed: []string{"librespeed"}, Interval: 15, Enabled: true}}
	// editSchedule order without the budget step: upsert, delete, two switch writes,
	// then the two statements of the single syncMirrors call.
	applyAndSync := func(tx pgx.Tx) error {
		if err := store.applySchedule(t.Context(), tx, "node", rows, input); err != nil {
			return err
		}
		id := "node"
		return syncMirrors(t.Context(), tx, &id)
	}
	for i := 1; i <= 6; i++ {
		tx := &scheduleWriteFailure{failAt: i, err: boom}
		if err := applyAndSync(tx); !errors.Is(err, boom) || tx.calls != i {
			t.Fatalf("failure at write %d: got %d writes and %v", i, tx.calls, err)
		}
	}
	ok := &scheduleWriteFailure{}
	if err := store.applySchedule(t.Context(), ok, "node", rows, input); err != nil || ok.calls != 4 {
		t.Fatalf("applySchedule must not sync mirrors: got %d writes and %v", ok.calls, err)
	}
	if err := store.applySchedule(t.Context(), nil, "node", nil, input); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	tx := &scheduleWriteFailure{err: boom}
	store.Events = tx
	rows[0].Engine = "librespeed"
	if err := store.applySchedule(t.Context(), tx, "node", rows, input); !errors.Is(err, boom) || tx.calls != 0 {
		t.Fatal("event failure allowed write", err)
	}
}

func TestAC1UpsertEngineScheduleMissingNode(t *testing.T) {
	// A nil error with an empty command tag means zero rows were affected,
	// which happens when the node row vanished before the write.
	tx := &scheduleWriteFailure{failAt: 1}
	err := upsertEngineSchedule(t.Context(), tx, "node", EngineSchedule{Engine: "librespeed", Enabled: true, Interval: 30})
	if !errors.Is(err, ErrNotFound) || tx.calls != 1 {
		t.Fatalf("vanished node: got %d writes and %v, want ErrNotFound", tx.calls, err)
	}
}

func TestAC1EngineIdentityInScheduleTag(t *testing.T) {
	first := nodeScheduleETag([]scheduleRow{{Engine: "ookla", Revision: 2}})
	second := nodeScheduleETag([]scheduleRow{{Engine: "librespeed", Revision: 2}})
	if first == second {
		t.Fatalf("different engine has stale ETag %s", second)
	}
}
