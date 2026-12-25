// Package alerts evaluates alert rules incrementally and serves their durable events.
package alerts

import (
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jooservices/speedtest/internal/center/catalog"
)

var (
	ErrNotFound = errors.New("alert resource not found")
	ErrStale    = errors.New("alert entity tag is stale")
	ErrConflict = errors.New("alert state conflict")
	ErrInvalid  = errors.New("invalid alert input")
)

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// RuleInput is the complete owner-editable configuration for one rule.
// AllNodes selects every node; otherwise NodeIDs is a non-empty explicit scope.
type RuleInput struct {
	Engine   string
	Name     string
	Metric   string
	Op       string
	Value    float64
	ForTests int
	AllNodes bool
	NodeIDs  []string
	Severity string
	Channels []string
	Enabled  bool

	// KeepEngine makes ReplaceRule keep the engine pin of the locked revision
	// when Engine is empty (the owner API omitted it). CreateRule ignores it and
	// it is excluded from the idempotency request hash.
	KeepEngine bool `json:"-"`
}

// Rule is the public rule representation. Nodes is either "all" or a UUID list.
type Rule struct {
	Engine   string   `json:"engine,omitempty"`
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Metric   string   `json:"metric"`
	Op       string   `json:"op"`
	Value    float64  `json:"value"`
	ForTests int      `json:"forTests"`
	Nodes    any      `json:"nodes"`
	Severity string   `json:"severity"`
	Channels []string `json:"channels"`
	Enabled  bool     `json:"enabled"`
	Revision int64    `json:"-"`
	NodeIDs  []string `json:"-"`
	AllNodes bool     `json:"-"`
}

// Event is an alert's durable history row.
type Event struct {
	ID         string            `json:"id"`
	RuleID     *string           `json:"ruleId"`
	NodeID     *string           `json:"nodeId"`
	ISPID      *string           `json:"ispId"`
	Severity   string            `json:"severity"`
	TS         string            `json:"ts"`
	ResolvedAt *string           `json:"resolvedAt"`
	Title      string            `json:"title"`
	Detail     string            `json:"detail"`
	Acked      bool              `json:"acked"`
	Schedule   *ScheduleActivity `json:"schedule,omitempty"`
}

// ScheduleActivity is the narrow public projection of a test.overdue or test.on_schedule event: only what Alert
// Activity needs for age, expected time and engine. Event and Kind are stable codes the client localizes.
type ScheduleActivity struct {
	Event  string `json:"event"`
	Engine string `json:"engine"`
	DueAt  string `json:"dueAt"`
	Kind   string `json:"kind"`
}

var scheduleKinds = map[string]bool{"late": true, "never_measured": true}

// scheduleProjection validates the row's schedule column. Unrelated or incomplete events, including rows written
// before due_at_utc existed, yield nil so the field is omitted.
func scheduleProjection(raw []byte) *ScheduleActivity {
	if len(raw) == 0 {
		return nil
	}
	var s ScheduleActivity
	if json.Unmarshal(raw, &s) != nil {
		return nil
	}
	if s.Event != "test.overdue" && s.Event != "test.on_schedule" {
		return nil
	}
	due, err := time.Parse(time.RFC3339, s.DueAt)
	if err != nil || s.Engine == "" || strings.TrimSpace(s.Engine) != s.Engine || !scheduleKinds[s.Kind] {
		return nil
	}
	s.DueAt = due.UTC().Format(time.RFC3339)
	return &s
}

// EventFilter selects alert activity without changing its stable ordering. State "open" keeps the historical
// unacknowledged-only view. Ongoing (unresolved) and Unacked are independent: "" matches any, otherwise "true" or
// "false". A non-zero AsOf bounds ts so new events cannot enter a fixed set. A non-zero CursorTS with CursorID makes
// ListEvents continue strictly after that (ts, id) in newest-first order: acknowledging, resolving or adding events
// before the cursor then cannot shift or hide the remaining pages, as an offset over the live set would.
type EventFilter struct {
	State    string
	Severity string
	NodeID   string
	ISPID    string
	Ongoing  string
	Unacked  string
	AsOf     time.Time
	CursorTS time.Time
	CursorID string
}

// MaxAckIDs bounds one selective acknowledgement preview or confirmation.
const MaxAckIDs = 500

// AckPreview is the unacknowledged scope a selective acknowledgement would change, newest first. AsOf pins the
// scope so a confirmation with the same filter cannot include events that arrived after the preview.
type AckPreview struct {
	Total     int      `json:"total"`
	IDs       []string `json:"ids"`
	Truncated bool     `json:"truncated"`
	AsOf      string   `json:"asOf"`
}

var severities = map[string]bool{"info": true, "warn": true, "crit": true}

// NormalizeRule validates the OpenAPI rule constraints and returns stable IDs
// and whitespace without changing the requested rule semantics.
func NormalizeRule(in RuleInput) (RuleInput, error) {
	if in.Engine != "" && in.Engine != "ookla" && in.Engine != "librespeed" {
		return RuleInput{}, ErrInvalid
	}
	in.Name = strings.TrimSpace(in.Name)
	if utf8.RuneCountInString(in.Name) < 1 || utf8.RuneCountInString(in.Name) > 200 ||
		!catalog.ValidThreshold(in.Metric, in.Op, in.Value, in.ForTests) || !catalog.ValidOperator(in.Op) || math.IsNaN(in.Value) || math.IsInf(in.Value, 0) || in.Value < 0 ||
		in.ForTests < 1 || in.ForTests > 1000 || !severities[in.Severity] || len(in.Channels) < 1 || len(in.Channels) > len(catalog.Channels()) {
		return RuleInput{}, ErrInvalid
	}
	if in.AllNodes {
		if len(in.NodeIDs) != 0 {
			return RuleInput{}, ErrInvalid
		}
	} else {
		if len(in.NodeIDs) < 1 || len(in.NodeIDs) > 100 {
			return RuleInput{}, ErrInvalid
		}
		seen := make(map[string]bool, len(in.NodeIDs))
		for i, id := range in.NodeIDs {
			id = strings.ToLower(strings.TrimSpace(id))
			if !uuidPattern.MatchString(id) || seen[id] {
				return RuleInput{}, ErrInvalid
			}
			seen[id] = true
			in.NodeIDs[i] = id
		}
		sort.Strings(in.NodeIDs)
	}
	seenChannels := make(map[string]bool, len(in.Channels))
	for _, channel := range in.Channels {
		if _, ok := catalog.LookupChannel(channel); !ok || seenChannels[channel] {
			return RuleInput{}, ErrInvalid
		}
		seenChannels[channel] = true
	}
	in.Channels = append([]string(nil), in.Channels...)
	return in, nil
}

func ruleView(r Rule) Rule {
	// Migration 00029 stored display thresholds for these two events. Project
	// only those defaults onto the API contract, without changing stored data.
	if r.ForTests == 1 && ((r.Metric == "offline" && r.Op == ">" && r.Value == 3) ||
		(r.Metric == "ip_changed" && r.Op == "=" && r.Value == 0)) {
		r.Op, r.Value = "=", 1
	}
	if r.AllNodes {
		r.Nodes = "all"
	} else {
		r.Nodes = append([]string(nil), r.NodeIDs...)
	}
	return r
}

type streakTransition struct {
	count     int
	active    bool
	opened    bool
	resolved  bool
	recovered bool
}

func advanceStreak(count int, active, hit bool, threshold int) streakTransition {
	if !hit {
		return streakTransition{resolved: active, recovered: !active && count > 0}
	}
	if count < threshold {
		count++
	}
	opened := !active && count >= threshold
	return streakTransition{count: count, active: active || opened, opened: opened}
}

func compare(value float64, op string, threshold float64) bool {
	switch op {
	case "<":
		return value < threshold
	case ">":
		return value > threshold
	case "<=":
		return value <= threshold
	case ">=":
		return value >= threshold
	case "=":
		return value == threshold
	default:
		return false
	}
}

func ruleText(r Rule) string {
	if r.Metric == "failed" {
		return strconv.Itoa(r.ForTests) + " failed tests in a row"
	}
	labels := map[string]string{"down_pct": "Download", "up_pct": "Upload", "ping": "Latency", "jitter": "Jitter", "loss": "Packet loss"}
	units := map[string]string{"down_pct": "% of expected", "up_pct": "% of expected", "ping": " ms", "jitter": " ms", "loss": "%"}
	return labels[r.Metric] + " " + r.Op + " " + strconv.FormatFloat(r.Value, 'f', -1, 64) + units[r.Metric] + " for " + strconv.Itoa(r.ForTests) + " tests in a row"
}
