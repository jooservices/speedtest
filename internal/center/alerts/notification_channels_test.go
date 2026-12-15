package alerts

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type fixedChannelReadiness struct {
	channels []string
	err      error
}

func (f fixedChannelReadiness) ConfiguredChannels(context.Context, pgx.Tx, []string) ([]string, error) {
	return f.channels, f.err
}

type notificationOutboxTx struct {
	fakeTx
	err   error
	calls int
	args  []any
}

func (tx *notificationOutboxTx) Exec(_ context.Context, _ string, args ...any) (pgconn.CommandTag, error) {
	tx.calls++
	tx.args = args
	return pgconn.CommandTag{}, tx.err
}

func TestEnqueueNotificationFiltersConfiguredChannels(t *testing.T) {
	configurationErr := errors.New("configuration read failed")
	outboxErr := errors.New("outbox write failed")
	tests := []struct {
		name       string
		readiness  ChannelReadiness
		execErr    error
		wantQueued bool
		wantCalls  int
		wantErr    error
	}{
		{name: "missing readiness", wantCalls: 0},
		{name: "no configured channels", readiness: fixedChannelReadiness{}, wantCalls: 0},
		{name: "configuration error", readiness: fixedChannelReadiness{err: configurationErr}, wantCalls: 0, wantErr: configurationErr},
		{name: "outbox error", readiness: fixedChannelReadiness{channels: []string{"email"}}, execErr: outboxErr, wantCalls: 1, wantErr: outboxErr},
		{name: "configured channel", readiness: fixedChannelReadiness{channels: []string{"email"}}, wantQueued: true, wantCalls: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tx := &notificationOutboxTx{err: test.execErr}
			store := &Store{ChannelReadiness: test.readiness}
			queued, err := store.enqueueNotification(t.Context(), tx, "event-id", []string{"email", "telegram"})
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("enqueue error = %v, want %v", err, test.wantErr)
			}
			if queued != test.wantQueued || tx.calls != test.wantCalls {
				t.Fatalf("queued/calls = %t/%d, want %t/%d", queued, tx.calls, test.wantQueued, test.wantCalls)
			}
			if test.wantQueued {
				channels, ok := tx.args[1].([]string)
				if !ok || !slices.Equal(channels, []string{"email"}) {
					t.Fatalf("outbox channels = %v, want [email]", tx.args[1])
				}
			}
		})
	}
}
