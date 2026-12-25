//go:build integration

package ownerapi

import (
	"errors"
	"testing"
)

func TestRunCommandCanBeRecoveredAfterLostReply(t *testing.T) {
	pool, ctx := openPool(t)
	node := seedNode(t, ctx, pool, 1, "run recovery", nil)
	other := seedNode(t, ctx, pool, 2, "other node", nil)
	store := &Store{DB: pool}
	const commandID = "00000000-0000-4000-8000-000000000250"
	type outcome struct {
		command map[string]any
		err     error
	}
	ready := make(chan struct{})
	results := make(chan outcome, 2)
	for range 2 {
		go func() {
			<-ready
			command, err := store.QueueRun(ctx, node, commandID)
			results <- outcome{command, err}
		}()
	}
	close(ready)
	for range 2 {
		result := <-results
		if result.err != nil || result.command["id"] != commandID {
			t.Fatalf("queued command = %v, error = %v", result.command, result.err)
		}
	}
	command, err := store.Command(ctx, node, commandID)
	if err != nil || command["status"] != "pending" {
		t.Fatalf("recover by known ID: %v %v", command, err)
	}
	if _, err := pool.Exec(ctx, "UPDATE agent_commands SET status='succeeded', acked_at=now() WHERE id=$1", commandID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE nodes SET enabled=false WHERE id=$1", node); err != nil {
		t.Fatal(err)
	}
	command, err = store.QueueRun(ctx, node, commandID)
	if err != nil || command["status"] != "succeeded" || command["id"] != commandID {
		t.Fatalf("terminal replay = %v %v", command, err)
	}
	if command, err := store.QueueRun(ctx, other, commandID); command != nil || !errors.Is(err, ErrConflict) {
		t.Fatalf("command ID reuse on other node = %v %v", command, err)
	}
	if _, err := store.Command(ctx, other, commandID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-node read = %v", err)
	}
	var count int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM agent_commands WHERE type='run_now'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("stored commands = %d %v", count, err)
	}
}
