package alerts

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jooservices/speedtest/internal/center/jobs"
)

// acknowledgeSelectedOperation scopes selective acknowledgement keys in api_idempotency apart from create-alert-rule.
const acknowledgeSelectedOperation = "acknowledge-selected-alert-events"

// ackSelection is the normalized confirmation an Idempotency-Key is bound to: every input that decides which events
// change, with IDs lower-cased and sorted so a retry listing them in another order is the same request. Cursor fields
// and the forced unacknowledged view do not affect the update and are left out.
type ackSelection struct {
	Open     bool     `json:"open"`
	Severity string   `json:"severity"`
	NodeID   string   `json:"nodeId"`
	ISPID    string   `json:"ispId"`
	Ongoing  string   `json:"ongoing"`
	AsOf     string   `json:"asOf"`
	IDs      []string `json:"ids"`
}

// ackSelectionResult is the confirmation response sealed in api_idempotency and replayed for a repeated key.
type ackSelectionResult struct {
	JobID string `json:"jobId"`
	Count int    `json:"count"`
}

// AcknowledgeSelected acknowledges only the listed events that are still unacknowledged and still match filter, and
// records the work as a job. It honors the 24-hour Idempotency-Key contract per principal: the first request under a
// key runs, and a retry of the same normalized request (IDs in any order or case, the same filter and AsOf) replays
// that job ID and count without changing anything, even when it arrives concurrently. A different request under a
// used key fails with ErrConflict and changes nothing. The job, the update and the sealed replay record commit
// together, so a failed or cancelled request leaves every event untouched. It returns the job ID, the number of events
// acknowledged and whether the result is a replay.
func (s *Store) AcknowledgeSelected(ctx context.Context, principal, key string, filter EventFilter, ids []string) (string, int, bool, error) {
	request, err := newAckSelection(filter, ids)
	if err != nil {
		return "", 0, false, err
	}
	scope, err := newIdempotentScope(principal, acknowledgeSelectedOperation, key, request)
	if err != nil {
		return "", 0, false, err
	}
	tx, replay, err := s.beginIdempotent(ctx, scope)
	if err != nil {
		return "", 0, false, err
	}
	if tx == nil {
		return decodeAckReplay(replay)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	result, err := acknowledgeSelectedTx(ctx, tx, filter, request.IDs)
	if err != nil {
		return "", 0, false, err
	}
	response, err := json.Marshal(result)
	if err != nil {
		return "", 0, false, err
	}
	if err = s.finishIdempotent(ctx, tx, scope, response); err != nil {
		return "", 0, false, err
	}
	return result.JobID, result.Count, false, nil
}

// newAckSelection validates ids and builds the request the key is bound to.
func newAckSelection(filter EventFilter, ids []string) (ackSelection, error) {
	clean, err := normalizeEventIDs(ids)
	if err != nil {
		return ackSelection{}, err
	}
	slices.Sort(clean)
	request := ackSelection{Open: filter.State == "open", Severity: filter.Severity, NodeID: strings.ToLower(filter.NodeID),
		ISPID: strings.ToLower(filter.ISPID), Ongoing: filter.Ongoing, IDs: clean}
	if !filter.AsOf.IsZero() {
		request.AsOf = filter.AsOf.UTC().Format(time.RFC3339Nano)
	}
	return request, nil
}

// acknowledgeSelectedTx records the job and the update in tx. A failed update returns at once: the caller rolls tx
// back, which discards the started job too, so no failed job is written that the rollback would only undo.
func acknowledgeSelectedTx(ctx context.Context, tx pgx.Tx, filter EventFilter, ids []string) (ackSelectionResult, error) {
	filter.Unacked = "true"
	where, args := eventWhere(filter)
	jobID, err := jobs.Start(ctx, tx, "alerts-acknowledge-selected")
	if err != nil {
		return ackSelectionResult{}, err
	}
	tag, err := tx.Exec(ctx, `UPDATE alert_events e SET acked = true WHERE e.id=ANY($8::uuid[]) AND `+where, append(args, ids)...)
	if err != nil {
		return ackSelectionResult{}, err
	}
	if err = jobs.Finish(ctx, tx, jobID, nil); err != nil {
		return ackSelectionResult{}, err
	}
	return ackSelectionResult{JobID: jobID, Count: int(tag.RowsAffected())}, nil
}

// decodeAckReplay returns the original job ID and count of a replayed confirmation.
func decodeAckReplay(replay []byte) (string, int, bool, error) {
	var result ackSelectionResult
	if err := json.Unmarshal(replay, &result); err != nil || result.JobID == "" {
		return "", 0, false, errors.New("stored alert acknowledgement response is invalid")
	}
	return result.JobID, result.Count, true, nil
}
