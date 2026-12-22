// Package report builds the monthly ISP and plan report: per ISP and node, delivered against advertised speed,
// p95, worst hours, failures, measurement gaps and IP changes, exported as JSON, CSV or PDF.
package report

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrInvalid reports a month, engine or ISP the caller may correct.
var ErrInvalid = errors.New("invalid report request")

// Pool is the part of a pgx pool the report needs. *pgxpool.Pool satisfies it. Build reads only inside one
// BeginTx snapshot and never falls back to reads outside a transaction.
type Pool interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}

// querier is the snapshot transaction Build passes to every read.
type querier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// snapshot makes row totals and enrichment, plan periods included, one consistent read.
var snapshot = pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}

// Row is one ISP on one node for the month.
type Row struct {
	ISPID               *string  `json:"ispId"`
	ISP                 string   `json:"isp"`
	ASN                 int64    `json:"asn"`
	NodeID              string   `json:"nodeId"`
	Node                string   `json:"node"`
	Plan                *string  `json:"plan"`
	AdvertisedDown      *float64 `json:"advertisedDownMbps"`
	AdvertisedUp        *float64 `json:"advertisedUpMbps"`
	Tests               int      `json:"tests"`
	Failures            int      `json:"failures"`
	AvgDown             *float64 `json:"avgDownMbps"`
	P95Down             *float64 `json:"p95DownMbps"`
	AvgUp               *float64 `json:"avgUpMbps"`
	P95Up               *float64 `json:"p95UpMbps"`
	DeliveredPct        *float64 `json:"deliveredPercent"`
	WorstHours          []int    `json:"worstHoursUtc"`
	MeasurementGapMin   *int     `json:"measurementGapMinutes"`
	EstimatedEmptySlots *int     `json:"estimatedEmptySlots"`
	HeartbeatAlerts     *int     `json:"heartbeatAlerts"`
	DowntimeMin         int      `json:"downtimeMinutes"` // Deprecated JSON alias. Zero also covers no samples.
	IPChanges           int      `json:"ipChanges"`

	// JOOST-252 plan history. These fields are additive. ISP and node metrics above are never split by period.
	PlanPeriods    []PlanPeriod `json:"planPeriods"`
	PlanCoverage   string       `json:"planCoverage"`
	UnmatchedTests int          `json:"unmatchedPlanTests"`
}

// Report is the whole month.
type Report struct {
	Month     string    `json:"month"`
	From      time.Time `json:"from"`
	To        time.Time `json:"to"`
	Partial   bool      `json:"partial"`
	Engine    string    `json:"engine"`
	Generated time.Time `json:"generatedAt"`
	Evidence  Evidence  `json:"evidence"`
	Rows      []Row     `json:"rows"`

	Timezone    string `json:"timezone"`
	PlanHistory string `json:"planHistory"`
}

// Store reads the report from PostgreSQL.
type Store struct {
	DB  Pool
	Now func() time.Time
}

var monthPattern = regexp.MustCompile(`^\d{4}-(0[1-9]|1[0-2])$`)

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// Window parses YYYY-MM into the UTC month [from, to). A month in the future is invalid.
func Window(month string, now time.Time) (time.Time, time.Time, error) {
	if !monthPattern.MatchString(month) {
		return time.Time{}, time.Time{}, fmt.Errorf("%w: month must be YYYY-MM", ErrInvalid)
	}
	from, err := time.Parse("2006-01", month)
	if err != nil || from.Year() < 2000 {
		return time.Time{}, time.Time{}, fmt.Errorf("%w: month must be YYYY-MM", ErrInvalid)
	}
	if from.After(now.UTC()) {
		return time.Time{}, time.Time{}, fmt.Errorf("%w: month is in the future", ErrInvalid)
	}
	return from, from.AddDate(0, 1, 0), nil
}

// PreviousMonth returns the month before now as YYYY-MM.
func PreviousMonth(now time.Time) string {
	n := now.UTC()
	return time.Date(n.Year(), n.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, -1, 0).Format("2006-01")
}

// engineClause scopes results to an explicit engine or each node's primary engine; engines are never mixed.
func engineClause(engine string) (string, []any) {
	if engine == "" {
		return "r.engine = n.primary_engine", nil
	}
	return "r.engine = $3", []any{engine}
}

// Both evidence streams use the latest IP change at the event time.
// A transition to an unknown provider must suppress any older ISP.
const historySQL = `
	LEFT JOIN LATERAL (
		SELECT h.to_isp_id AS isp_id, true AS found FROM node_ip_history h
		WHERE h.node_id = r.node_id AND h.ts <= r.ts
		ORDER BY h.ts DESC, h.id DESC LIMIT 1
	) history ON true`

const attributedSQL = `WITH attributed AS (
	SELECT r.*, COALESCE(r.isp_id, CASE WHEN history.found THEN history.isp_id ELSE prior.isp_id END) AS report_isp_id
	FROM results r JOIN nodes n ON n.id = r.node_id
	` + historySQL + `
	LEFT JOIN LATERAL (
		SELECT previous.isp_id FROM results previous
		WHERE previous.node_id = r.node_id AND previous.ts < r.ts AND previous.isp_id IS NOT NULL
		ORDER BY previous.ts DESC, previous.id DESC LIMIT 1
	) prior ON true
	WHERE r.ts >= $1 AND r.ts < $2 AND %s
)`

// Ookla-primary slots need the timestamped schedules mirror at the matching revision.
// Ookla-secondary slots need the engine row's own valid_since. The primary mirror never vouches for them.
// Other engines are never estimated.
// Empty epoch-grid slots between scheduled samples are estimates, never elapsed time.
// An ad hoc run closes a failed measurement interval but cannot fill a scheduled slot.
// Reminders resolve immediately with the producer's reminder detail. The
// acknowledgement flag can change later. Genuine openings may resolve at once.
// Cap each interval in seconds before summing to preserve exact half minutes.
const rowsSQL = `, slots AS (
	SELECT a.node_id, a.id, a.ts, a.status, a.down_mbps, a.up_mbps, a.report_isp_id, a.manual,
		CASE WHEN NOT a.manual AND n.enabled AND e.enabled AND a.engine='ookla' AND CASE WHEN n.primary_engine='ookla'
			THEN s.enabled AND s.updated_at <= a.ts ELSE e.valid_since <= a.ts END
			AND NOT EXISTS (SELECT 1 FROM settings WHERE key='quietStart' AND COALESCE(value #>> '{}','') <> '')
			AND (n.primary_engine <> 'ookla' OR (s.revision,s.interval_minutes,s.offset_minutes) = (e.revision,e.interval_minutes,e.offset_minutes))
		THEN floor((extract(epoch FROM a.ts)/60 - e.offset_minutes)/e.interval_minutes) END AS slot
	FROM attributed a JOIN nodes n ON n.id=a.node_id
	LEFT JOIN schedules s ON s.node_id=a.node_id AND a.engine='ookla' AND n.primary_engine='ookla'
	LEFT JOIN engine_schedules e ON e.node_id=a.node_id AND e.engine=a.engine
), intervals AS (
	SELECT slots.*,
		LEAD(ts,1,$2::timestamptz) OVER (PARTITION BY node_id ORDER BY ts,id) AS next_ts,
		LEAD(slot) OVER (PARTITION BY node_id,manual ORDER BY ts,id) AS next_slot
	FROM slots
), heartbeat AS (
	SELECT CASE WHEN history.found THEN history.isp_id ELSE r.isp_id END AS isp_id,
		r.node_id, COUNT(DISTINCT r.ts)::int AS openings
	FROM alert_events r
	` + historySQL + `
	WHERE r.event_key='node.offline' AND r.ts >= $1 AND r.ts < $2
		AND (r.resolved_at IS DISTINCT FROM r.ts OR r.detail IS DISTINCT FROM 'Node remains offline.')
	GROUP BY 1, r.node_id
), report_groups AS (
	SELECT report_isp_id, node_id FROM attributed
	UNION
	SELECT to_isp_id, node_id FROM node_ip_history
	WHERE ts >= $1 AND ts < $2 AND from_ip IS NOT NULL
	UNION
	SELECT isp_id, node_id FROM heartbeat
)
SELECT i.id::text, COALESCE(i.name, 'Unknown ISP'), COALESCE(i.asn, 0), n.id::text, n.name,
	COUNT(r.id)::int, COUNT(r.id) FILTER (WHERE r.status = 'failed')::int,
	AVG(r.down_mbps) FILTER (WHERE r.status <> 'failed'),
	percentile_cont(0.95) WITHIN GROUP (ORDER BY r.down_mbps) FILTER (WHERE r.status <> 'failed'),
	AVG(r.up_mbps) FILTER (WHERE r.status <> 'failed'),
	percentile_cont(0.95) WITHIN GROUP (ORDER BY r.up_mbps) FILTER (WHERE r.status <> 'failed'),
	ROUND(COALESCE(SUM(LEAST(extract(epoch FROM (r.next_ts - r.ts)), %d * 60)) FILTER (WHERE r.status='failed'),0) / 60)::int,
	SUM(GREATEST(r.next_slot-r.slot-1,0)) FILTER (WHERE r.slot IS NOT NULL AND r.next_slot IS NOT NULL)::int,
	h.openings
FROM report_groups g JOIN nodes n ON n.id = g.node_id
LEFT JOIN isps i ON i.id = g.report_isp_id
LEFT JOIN heartbeat h ON h.node_id=g.node_id AND h.isp_id IS NOT DISTINCT FROM g.report_isp_id
LEFT JOIN intervals r ON r.node_id = g.node_id AND r.report_isp_id IS NOT DISTINCT FROM g.report_isp_id
WHERE true %s
GROUP BY i.id, n.id, h.openings
ORDER BY lower(COALESCE(i.name, 'Unknown ISP')), COALESCE(i.asn, 0), lower(n.name)`

const worstSQL = `SELECT COALESCE(report_isp_id::text, ''), node_id::text, hr FROM (
	SELECT report_isp_id, node_id, extract(hour FROM ts AT TIME ZONE 'UTC')::int AS hr,
		row_number() OVER (PARTITION BY report_isp_id, node_id ORDER BY AVG(down_mbps), extract(hour FROM ts AT TIME ZONE 'UTC')) AS rn
	FROM attributed WHERE status <> 'failed' AND down_mbps IS NOT NULL
	GROUP BY report_isp_id, node_id, extract(hour FROM ts AT TIME ZONE 'UTC')
) w WHERE rn <= 3 ORDER BY report_isp_id, node_id, rn`

const changesSQL = `SELECT COALESCE(to_isp_id::text, ''), node_id::text, COUNT(*)::int FROM node_ip_history
WHERE ts >= $1 AND ts < $2 AND from_ip IS NOT NULL %s GROUP BY to_isp_id, node_id`

// periodSQL resolves the assignment and plan version effective at each sample's own timestamp.
// It uses indexed LATERAL lookups on (id, valid_from DESC), so late results use the plan in force at sample time.
// A plan is credited only when its ISP equals the active ISP at the sample.
// Samples before history coverage, or with no covering row, stay unknown_history.
// Gaps, heartbeats, empty slots, IP changes and worst hours stay row-level only, so periods never double-count them.
// Periods are contiguous runs per node and engine ordered by (ts, id), so A->B->A yields separate runs.
// Runs are computed before the optional ISP filter, so a filtered report keeps the same boundaries.
// A run entered by an observed ISP switch starts no earlier than its own first sample, and a run left by one ends no later
// than the next run's first sample. Assignment and plan version transitions keep their real effective timestamps.
// An ISP switch between two samples sharing one timestamp has no representable half-open boundary, so the earlier
// run's end and the later run's start are null (unknown). Ordering by (ts, id) still fixes ownership of each sample.
// Both bounds stay inside the real assignment and plan validity. Unknown assignments keep null bounds.
// A sample with an assignment but no plan version in force is bounded by the nearest preceding version end and the
// nearest following version start. Those lookups are gated on a missing version, so matched rows never run them.
// Unmatched periods keep explicit per-direction targets but drop plan-defaulted ones. The flags are preserved.
// This SQL is the single place targets are suppressed; a missing provenance flag keeps the target.
const periodSQL = `, sampled AS (
	SELECT a.id AS sample_id, a.node_id, a.report_isp_id, a.ts, a.engine, a.status, a.down_mbps, a.up_mbps, a.server_id,
		asg.id AS assignment_id, asg.isp_plan_id, asg.valid_from AS asg_from, asg.valid_to AS asg_to,
		asg.expected_down_mbps, asg.expected_up_mbps, asg.expected_down_isp_default, asg.expected_up_isp_default,
		pv.id AS version_id, pv.isp_id AS plan_isp_id, pv.name AS plan_name,
		pv.advertised_down_mbps, pv.advertised_up_mbps, pv.valid_from AS pv_from, pv.valid_to AS pv_to, gap.gap_from, gap.gap_to
	FROM attributed a
	LEFT JOIN LATERAL (
		SELECT x.* FROM node_plan_assignments x
		WHERE x.node_id = a.node_id AND x.valid_from <= a.ts
		ORDER BY x.valid_from DESC, x.id DESC LIMIT 1
	) asg ON asg.valid_to IS NULL OR asg.valid_to > a.ts
	LEFT JOIN LATERAL (
		SELECT v.* FROM isp_plan_versions v
		WHERE v.plan_id = asg.isp_plan_id AND v.valid_from <= a.ts
		ORDER BY v.valid_from DESC, v.id DESC LIMIT 1
	) pv ON pv.valid_to IS NULL OR pv.valid_to > a.ts
	LEFT JOIN LATERAL (
		SELECT (SELECT v.valid_to FROM isp_plan_versions v
				WHERE v.plan_id = asg.isp_plan_id AND v.valid_from <= a.ts
				ORDER BY v.valid_from DESC, v.id DESC LIMIT 1) AS gap_from,
			(SELECT v.valid_from FROM isp_plan_versions v
				WHERE v.plan_id = asg.isp_plan_id AND v.valid_from > a.ts
				ORDER BY v.valid_from, v.id LIMIT 1) AS gap_to
		WHERE asg.isp_plan_id IS NOT NULL AND pv.id IS NULL
	) gap ON true
), classified AS (
	SELECT sampled.*, CASE
		WHEN report_isp_id IS NULL THEN 'unknown_isp'
		WHEN assignment_id IS NULL THEN 'unknown_history'
		WHEN isp_plan_id IS NULL THEN 'no_plan'
		WHEN version_id IS NULL THEN 'unknown_history'
		WHEN plan_isp_id <> report_isp_id THEN 'isp_mismatch'
		ELSE 'matched' END AS quality
	FROM sampled
), marked AS (
	SELECT classified.*, LEAD(ts) OVER w AS next_ts,
		CASE WHEN LAG(sample_id) OVER w IS NOT NULL AND LAG(report_isp_id) OVER w IS DISTINCT FROM report_isp_id THEN 1 ELSE 0 END AS isp_change,
		CASE WHEN LAG(sample_id) OVER w IS NOT NULL AND LAG(report_isp_id) OVER w IS DISTINCT FROM report_isp_id
			AND LAG(ts) OVER w = ts THEN 1 ELSE 0 END AS tie_change,
		CASE WHEN LAG(sample_id) OVER w IS NOT NULL AND (LAG(report_isp_id) OVER w IS DISTINCT FROM report_isp_id
			OR LAG(quality) OVER w IS DISTINCT FROM quality OR LAG(assignment_id) OVER w IS DISTINCT FROM assignment_id
			OR LAG(version_id) OVER w IS DISTINCT FROM version_id OR LAG(gap_from) OVER w IS DISTINCT FROM gap_from
			OR LAG(gap_to) OVER w IS DISTINCT FROM gap_to) THEN 1 ELSE 0 END AS change
	FROM classified
	WINDOW w AS (PARTITION BY node_id, engine ORDER BY ts, sample_id)
), runs AS (
	SELECT marked.*, SUM(change) OVER w AS run, LEAD(isp_change) OVER w AS next_isp_change, LEAD(tie_change) OVER w AS next_tie_change
	FROM marked
	WINDOW w AS (PARTITION BY node_id, engine ORDER BY ts, sample_id ROWS UNBOUNDED PRECEDING)
)
SELECT COALESCE(report_isp_id::text, ''), node_id::text, quality, engine, assignment_id, version_id,
	CASE WHEN assignment_id IS NOT NULL AND MAX(tie_change) = 0 THEN GREATEST(MIN(asg_from), MIN(pv_from), MIN(gap_from), $1::timestamptz,
		MIN(ts) FILTER (WHERE isp_change = 1)) END,
	CASE WHEN assignment_id IS NOT NULL AND COALESCE(MAX(next_tie_change), 0) = 0 THEN LEAST(MIN(asg_to), MIN(pv_to), MIN(gap_to), $2::timestamptz,
		MIN(next_ts) FILTER (WHERE next_isp_change = 1)) END,
	MIN(ts), MAX(ts),
	CASE WHEN quality = 'matched' THEN MIN(plan_name) END,
	CASE WHEN quality = 'matched' THEN MIN(advertised_down_mbps) END,
	CASE WHEN quality = 'matched' THEN MIN(advertised_up_mbps) END,
	MIN(expected_down_mbps) FILTER (WHERE quality = 'matched' OR expected_down_isp_default IS NOT TRUE),
	MIN(expected_up_mbps) FILTER (WHERE quality = 'matched' OR expected_up_isp_default IS NOT TRUE), bool_and(expected_down_isp_default), bool_and(expected_up_isp_default),
	COUNT(*)::int, COUNT(*) FILTER (WHERE status = 'failed')::int,
	COUNT(down_mbps) FILTER (WHERE status <> 'failed')::int, COUNT(up_mbps) FILTER (WHERE status <> 'failed')::int,
	COUNT(DISTINCT server_id)::int,
	AVG(down_mbps) FILTER (WHERE status <> 'failed'),
	percentile_cont(0.95) WITHIN GROUP (ORDER BY down_mbps) FILTER (WHERE status <> 'failed'),
	AVG(up_mbps) FILTER (WHERE status <> 'failed'),
	percentile_cont(0.95) WITHIN GROUP (ORDER BY up_mbps) FILTER (WHERE status <> 'failed'),
	MAX(tie_change) = 1, COALESCE(MAX(next_tie_change), 0) = 1
FROM runs
WHERE true %s
GROUP BY report_isp_id, node_id, engine, run, quality, assignment_id, version_id
ORDER BY report_isp_id, node_id, MIN(ts), engine, run`

// Plan qualities. Only QualityMatched carries plan values or plan percentages.
const (
	QualityMatched        = "matched"
	QualityNoPlan         = "no_plan"
	QualityISPMismatch    = "isp_mismatch"
	QualityUnknownHistory = "unknown_history"
	QualityUnknownISP     = "unknown_isp"
)

const planHistoryBasis = "versioned_at_sample_time"

// PlanPeriod is one comparable effective period for an ISP and node.
// It covers one contiguous run of samples on one node and engine with a single ISP, assignment snapshot and plan version,
// each resolved at the sample's own timestamp. Effective bounds never overlap adjacent observed runs; a bound that
// would fall on a same-instant ISP switch is null because no half-open boundary can separate those samples.
// Plan values come from verified plan versions. Expected values are the node's separate targets at that time.
type PlanPeriod struct {
	Quality           string     `json:"quality"`
	Engine            string     `json:"engine"`
	AssignmentVersion *int64     `json:"assignmentVersion"`
	PlanVersion       *int64     `json:"planVersion"`
	EffectiveFrom     *time.Time `json:"effectiveFrom"`
	EffectiveTo       *time.Time `json:"effectiveTo"`
	FirstSample       time.Time  `json:"firstSampleAt"`
	LastSample        time.Time  `json:"lastSampleAt"`

	Plan                 *string  `json:"plan"`
	PlanDown             *float64 `json:"planDownMbps"`
	PlanUp               *float64 `json:"planUpMbps"`
	ExpectedDown         *float64 `json:"expectedDownMbps"`
	ExpectedUp           *float64 `json:"expectedUpMbps"`
	ExpectedDownFromPlan *bool    `json:"expectedDownPlanDefault"`
	ExpectedUpFromPlan   *bool    `json:"expectedUpPlanDefault"`

	Tests       int      `json:"tests"`
	Failures    int      `json:"failures"`
	DownSamples int      `json:"downSamples"`
	UpSamples   int      `json:"upSamples"`
	Servers     int      `json:"distinctServers"`
	AvgDown     *float64 `json:"avgDownMbps"`
	P95Down     *float64 `json:"p95DownMbps"`
	AvgUp       *float64 `json:"avgUpMbps"`
	P95Up       *float64 `json:"p95UpMbps"`

	// tieFrom and tieTo mark a bound left null by a same-instant ISP switch. Exports keep that side open
	// instead of clamping it to the month. They are never serialized.
	tieFrom, tieTo bool

	PlanDownPct     *float64 `json:"planDownPercent"`
	PlanUpPct       *float64 `json:"planUpPercent"`
	ExpectedDownPct *float64 `json:"expectedDownPercent"`
	ExpectedUpPct   *float64 `json:"expectedUpPercent"`
}

type metricKey struct{ isp, node string }

// query is one request's window, engine scope and optional ISP filter.
type query struct {
	from, through time.Time
	clause        string
	args          []any
	ispID         string
}

// ispFilter appends the optional ISP argument and returns the predicate on column.
func (q query) ispFilter(column string) ([]any, string) {
	if q.ispID == "" {
		return q.args, ""
	}
	args := append(append([]any{}, q.args...), q.ispID)
	return args, fmt.Sprintf("AND %s = $%d::uuid", column, len(args))
}

// Build assembles the report for month (YYYY-MM). ispID limits it to one ISP when not empty.
func (s *Store) Build(ctx context.Context, month, engine, ispID string) (Report, error) {
	now := s.now()
	from, to, err := Window(month, now)
	if err != nil {
		return Report{}, err
	}
	clause, extra := engineClause(engine)
	evidence := measurementEvidence(now, to)
	q := query{from: from, through: evidence.Through, clause: clause, args: append([]any{from, evidence.Through}, extra...), ispID: ispID}
	out := Report{Month: month, From: from, To: to, Partial: to.After(now), Engine: engine, Generated: now, Evidence: evidence, Rows: []Row{},
		Timezone: "UTC", PlanHistory: planHistoryBasis}
	rowArgs, filter := q.ispFilter("g.report_isp_id")
	rowSQL := fmt.Sprintf(attributedSQL, clause) + fmt.Sprintf(rowsSQL, evidence.CapMinutes, filter)
	// One read-only snapshot covers row totals and enrichment, so a result committed meanwhile appears only in
	// the next report. BeginTxFunc rolls back on any error and commits otherwise, also when there are no rows.
	err = pgx.BeginTxFunc(ctx, s.DB, snapshot, func(tx pgx.Tx) error {
		if err := scanRows(ctx, tx, &out, rowSQL, rowArgs); err != nil || len(out.Rows) == 0 {
			return err
		}
		return enrich(ctx, tx, &out, q)
	})
	if err != nil {
		return Report{}, err
	}
	return out, nil
}

func enrich(ctx context.Context, db querier, out *Report, q query) error {
	worst, err := worstHours(ctx, db, q)
	if err != nil {
		return err
	}
	changes, err := ipChanges(ctx, db, q)
	if err != nil {
		return err
	}
	periods, err := planPeriods(ctx, db, q)
	if err != nil {
		return err
	}
	for i := range out.Rows {
		row := &out.Rows[i]
		key := metricKey{isp: stringValue(row.ISPID), node: row.NodeID}
		row.WorstHours, row.IPChanges = worst[key], changes[key]
		if row.WorstHours == nil {
			row.WorstHours = []int{}
		}
		row.applyPeriods(periods[key])
	}
	return nil
}

func worstHours(ctx context.Context, db querier, q query) (map[metricKey][]int, error) {
	worst := map[metricKey][]int{}
	return worst, collect(ctx, db, fmt.Sprintf(attributedSQL, q.clause)+worstSQL, q.args, func(rows pgx.Rows) error {
		var key metricKey
		var hour int
		if err := rows.Scan(&key.isp, &key.node, &hour); err != nil {
			return err
		}
		worst[key] = append(worst[key], hour)
		return nil
	})
}

func ipChanges(ctx context.Context, db querier, q query) (map[metricKey]int, error) {
	changes := map[metricKey]int{}
	args, filter := query{args: []any{q.from, q.through}, ispID: q.ispID}.ispFilter("to_isp_id")
	return changes, collect(ctx, db, fmt.Sprintf(changesSQL, filter), args, scanCount(changes))
}

func planPeriods(ctx context.Context, db querier, q query) (map[metricKey][]PlanPeriod, error) {
	periods := map[metricKey][]PlanPeriod{}
	args, filter := q.ispFilter("report_isp_id")
	sql := fmt.Sprintf(attributedSQL, q.clause) + fmt.Sprintf(periodSQL, filter)
	return periods, collect(ctx, db, sql, args, func(rows pgx.Rows) error {
		var key metricKey
		p, err := scanPeriod(rows, &key)
		if err != nil {
			return err
		}
		periods[key] = append(periods[key], p)
		return nil
	})
}

func scanPeriod(rows pgx.Rows, key *metricKey) (PlanPeriod, error) {
	var p PlanPeriod
	if err := rows.Scan(&key.isp, &key.node, &p.Quality, &p.Engine, &p.AssignmentVersion, &p.PlanVersion,
		&p.EffectiveFrom, &p.EffectiveTo, &p.FirstSample, &p.LastSample, &p.Plan, &p.PlanDown, &p.PlanUp,
		&p.ExpectedDown, &p.ExpectedUp, &p.ExpectedDownFromPlan, &p.ExpectedUpFromPlan,
		&p.Tests, &p.Failures, &p.DownSamples, &p.UpSamples, &p.Servers,
		&p.AvgDown, &p.P95Down, &p.AvgUp, &p.P95Up, &p.tieFrom, &p.tieTo); err != nil {
		return PlanPeriod{}, err
	}
	p.FirstSample, p.LastSample = p.FirstSample.UTC(), p.LastSample.UTC()
	p.EffectiveFrom, p.EffectiveTo = utcTime(p.EffectiveFrom), utcTime(p.EffectiveTo)
	if p.Quality != QualityMatched {
		p.Plan, p.PlanDown, p.PlanUp = nil, nil, nil
	}
	p.PlanDownPct, p.PlanUpPct = percent(p.AvgDown, p.PlanDown), percent(p.AvgUp, p.PlanUp)
	p.ExpectedDownPct, p.ExpectedUpPct = percent(p.AvgDown, p.ExpectedDown), percent(p.AvgUp, p.ExpectedUp)
	return p, nil
}

// utcTime returns a UTC copy so pgx session-zone times serialize with a Z suffix. Nil stays nil.
func utcTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func percent(value, base *float64) *float64 {
	if value == nil || base == nil || *base <= 0 {
		return nil
	}
	pct := *value / *base * 100
	return &pct
}

// applyPeriods attaches periods. The legacy plan fields are set only when one matched period covers every test.
// They are never blended across periods and never taken from the current plan.
func (r *Row) applyPeriods(periods []PlanPeriod) {
	r.PlanPeriods = periods
	if r.PlanPeriods == nil {
		r.PlanPeriods = []PlanPeriod{}
	}
	for _, p := range r.PlanPeriods {
		if p.Quality != QualityMatched {
			r.UnmatchedTests += p.Tests
		}
	}
	r.PlanCoverage = coverage(r.Tests, r.UnmatchedTests)
	if len(periods) == 1 && periods[0].Quality == QualityMatched {
		p := periods[0]
		r.Plan, r.AdvertisedDown, r.AdvertisedUp, r.DeliveredPct = p.Plan, p.PlanDown, p.PlanUp, p.PlanDownPct
	}
}

func coverage(tests, unmatched int) string {
	switch {
	case tests == 0:
		return "no_samples"
	case unmatched == 0:
		return "complete"
	case unmatched == tests:
		return "none"
	}
	return "partial"
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func scanCount(into map[metricKey]int) func(pgx.Rows) error {
	return func(rows pgx.Rows) error {
		var key metricKey
		var n int
		if err := rows.Scan(&key.isp, &key.node, &n); err != nil {
			return err
		}
		into[key] = n
		return nil
	}
}

func collect(ctx context.Context, db querier, sql string, args []any, each func(pgx.Rows) error) error {
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := each(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func scanRows(ctx context.Context, db querier, out *Report, sql string, args []any) error {
	return collect(ctx, db, sql, args, func(rows pgx.Rows) error {
		var r Row
		if err := rows.Scan(&r.ISPID, &r.ISP, &r.ASN, &r.NodeID, &r.Node,
			&r.Tests, &r.Failures, &r.AvgDown, &r.P95Down, &r.AvgUp, &r.P95Up, &r.DowntimeMin, &r.EstimatedEmptySlots, &r.HeartbeatAlerts); err != nil {
			return err
		}
		if r.Tests > 0 {
			r.MeasurementGapMin = &r.DowntimeMin
		}
		out.Rows = append(out.Rows, r)
		return nil
	})
}
