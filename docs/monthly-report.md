# Monthly ISP and plan report (JOOST-79)

For one UTC month, one row per ISP and node:

| Column | Meaning |
|---|---|
| Plan, advertised down/up | Legacy fields, set only when one `matched` plan period covers every test of the row; otherwise blank (see Plan history) |
| Tests, failures | Tests of the month in the node's engine, and how many failed |
| Avg / p95 down, avg / p95 up | Over tests that did not fail |
| Delivered % | Average download as a percentage of the advertised download; blank whenever the legacy plan fields are blank |
| Worst hours (UTC) | The three hours of the day with the lowest average download for this ISP and node |
| Measurement gap (min) | Minutes from each failed test to the next result or cutoff, capped at 24 hours per failure |
| Est. empty slots | Estimated empty schedule slots between comparable non-manual samples |
| Heartbeat alerts | Distinct recorded openings of node offline alerts, independent of the test engine |
| IP changes | Actual address transitions for this ISP and node; an initial observation is not a change, and a transition belongs to its destination ISP |

An unlinked result inherits the ISP from the latest IP-history event at the measurement time, then from an earlier ISP-linked result only when no IP-history event exists. If the latest event has no ISP, or neither source identifies an ISP, the report includes an `Unknown ISP` row with `ispId: null`, ASN `0`, and no plan. IP-only transitions also create a row, even when the node has no test in that ISP during the month. A transition with no destination ISP belongs to `Unknown ISP`, never to its previous provider.

Engines are never blended: without `engine` each node uses its primary engine (JOOST-71).

## Reading the evidence (JOOST-251)

**Availability is unknown.** A failed speed test followed by a success 60 minutes later gives one failure and a 60-minute measurement gap. Even 60 intervening heartbeats show only contact with the center. The report has no independent end-to-end reachability observations, so it confirms zero outage intervals. This says nothing about actual uptime.

The window starts at the UTC month boundary and excludes `evidence.through`, the earlier of the next month and `generatedAt`. The JSON `to` field still identifies the next month. The preview uses the selected language. CSV, PDF and scheduled email carry the same explanation in English and Vietnamese.

- **Speed tests** are ordered by measurement time and result ID for each node and selected engine. Any next result, including a manual or failed attempt, ends the preceding interval. An open interval ends at the cutoff. Each interval belongs to the ISP at the failure, even if the next test changes providers. Cap each interval at 1,440 minutes, sum by ISP and node, then round once to the nearest minute with half minutes rounded up. A late result can shorten a gap on the next build. Results outside the window contribute no time.
- **Estimated empty slots** use the agent's UTC grid of Unix epoch plus offset and multiples of the interval. Only count empty slots strictly between two non-manual results in the same node and engine, including failed attempts. Attribute the estimate to the first result's row. An ad hoc result cannot fill a scheduled slot. Only Ookla results are estimated. LibreSpeed and any other engine always report null.

**When Ookla is the node's primary engine**, the estimate requires all of the following:

- an enabled node;
- an enabled, timestamped Ookla schedule mirror already in effect at the first result;
- a matching engine revision, interval and offset;
- no configured quiet hours.

**When Ookla is a secondary engine** (for example under LibreSpeed), the primary engine's mirror is never used. The estimate instead requires all of the following:

- an enabled node;
- an enabled Ookla engine schedule whose `valid_since` is at or before the first result;
- no configured quiet hours.

In the secondary case, the grid uses that engine row's own interval and offset.

**How `valid_since` is set.** The database sets it when a row is inserted without an explicit value. It is reset whenever the row's revision, interval, offset or enabled state changes, including stagger and quiet-hour revision bumps. Rows that existed before migration 41 keep a null value. Their slots therefore stay null until the next change.

If the schedule changes later, the old revision is no longer verifiable and a rebuilt report returns null. The original speed-test interval remains independent of schedule history. No assumption is made before the first comparable pair or after the last. Empty slots can reflect delayed uploads or pauses.
- **Heartbeat alerts** count distinct `node.offline` opening timestamps in the window by node and the ISP from the latest IP history at opening. An explicit transition to an unknown ISP stays unknown. Only if history is absent does the report use the ISP recorded on the alert, which may come from an earlier test on another engine. The alert producer marks reminders acknowledged and resolved at their own timestamp. The report excludes these reminders while retaining an opening that resolves immediately. Recovery leaves the original opening count intact. Alert-only rows can appear without any tests. This signal is independent of the engine filter, so do not sum it across engine reports. The center keeps only the latest heartbeat on each node. Missing alerts cannot establish continuous contact.

Only failed tests contribute minutes. Empty slots and alerts are counts, even when they overlap a measurement gap.

### Compatibility

Use `rows[].measurementGapMinutes`, `estimatedEmptySlots` and `heartbeatAlerts`. A JSON null, empty CSV cell or dash means the row has no tests, no comparable scheduled pair or no recorded alert respectively. Zero gap minutes with tests can mean no failures or a rounded total of less than half a minute. The deprecated numeric `downtimeMinutes` remains readable and returns zero for a row without tests. The first 17 CSV headers keep their original order. Column 16, `downtime_minutes`, is a deprecated alias with the same zero fallback as JSON. Use column 18, `measurement_gap_minutes`, to distinguish missing data. Each row includes availability and the confirmed interval count. The first data row carries the bilingual report definition once in `evidence`. Neither legacy field proves an outage. When an older center omits the evidence definition, the preview labels the missing details and omits both the cap and the confirmed count.

When there are no matching rows, one extra header cell follows the standard headers. It starts with a fixed bilingual prefix, "No matching records / Không có bản ghi phù hợp" followed by the single-line bilingual note. The note carries the reporting period and the availability caveat. No placeholder or fake data row is created.

Boundary timestamps (RFC 3339, UTC) are shown as full dates in the UI locale and always use the UTC time zone, whatever the browser's local zone. If the source value has fractional seconds (1 to 9 digits), those digits are appended exactly as received. The separator is a comma for Vietnamese and a dot for every other language.

## Plan history (JOOST-252)

These fields are additive. Existing JSON fields, CSV columns and caveats keep their meaning, and ISP and node metrics are never split by period. The report adds `timezone` and `planHistory`. Each row adds `planPeriods`, `planCoverage` and `unmatchedPlanTests`.

Each period is a dated snapshot for part of a row's tests: `quality`, `engine`, `assignmentVersion`, `planVersion`, `effectiveFrom` and `effectiveTo` (each nullable), and `firstSampleAt` and `lastSampleAt`.

| Quality | Meaning |
|---|---|
| `matched` | A verified plan version whose ISP matches the row |
| `no_plan` | The node's assignment has no plan |
| `isp_mismatch` | The plan's ISP differs from the row's ISP |
| `unknown_history` | No covering assignment or plan version, including samples before history coverage |

- Plan name, `planDownMbps`, `planUpMbps`, `planDownPercent` and `planUpPercent` come from verified plan versions and are null unless the period is `matched`.
- `expectedDownMbps` and `expectedUpMbps` are the node's separate targets at that time, not plan values. `expectedDownPlanDefault` and `expectedUpPlanDefault` are true for a plan default and false for a personal target. Expected values, flags and percentages can be null.
- Counts: `tests`; `failures`, which are included in `tests`, so `tests` is the failure denominator; `downSamples` and `upSamples`, counted separately; and `distinctServers`, the server mix as a count without server identities. Speeds are Mbps.
- `unmatchedPlanTests` counts tests in periods that are not `matched`. `planCoverage` is `no_samples` without tests and `partial` when only some tests are unmatched; other codes mark none or all unmatched.

### Periods and attribution

- Each sample is attributed to the node assignment and plan version in effect at its sample time, not to the current plan or targets.
- A period is a consecutive run of samples. When an ISP returns on the same engine after samples from a different ISP, its later samples form a separate run and are not merged with the earlier one.
- `effectiveFrom` and `effectiveTo` are constrained by the neighboring runs, so a period's bounds never overlap the run before or after it.
- When the ISP changes between two samples taken at the same instant, no half-open time boundary can separate them. The earlier run's `effectiveTo` and the later run's `effectiveFrom` are then null (unavailable) rather than a misleading time. Samples sharing an instant are ordered by result id, so each belongs to exactly one run; counts and metrics are unchanged, and all other bounds keep their usual values. In CSV exports these tied sides are blank and the PDF shows them as unknown (`unknown / không rõ`), never as open. This unknown display applies to tied sides even when the plan assignment is unknown. Other null bounds are clamped to the report month, and the PDF shows `open / mở` only for a range with no bounds inside the report month.
- `unknown_history` covers samples taken before history coverage began and samples with no covering assignment or plan version. Nothing is inferred retroactively.

### Linking a plan

The row's ISP is discovered from IP history or an earlier linked result, as above. For a row without a matched plan, the preview can show "Assign an ISP plan in {node} settings", which opens the node page; attach a plan for that ISP there. Linking is not retroactive: periods follow the assignment and plan versions in effect at each sample, so older samples are not rewritten, and samples before history coverage stay `unknown_history`.

### No plan

An unmatched period, including `no_plan`, has no plan value or plan percentage. Explicit node targets are still available per direction: a direction with a personal target keeps its expected value and percentage. A direction that uses a plan default has its expected value and percentage suppressed (null), because the default cannot be tied to a matched plan. Exports add a fixed bilingual explanation to such periods.

### Exports

| Format | Sharing | Content |
|---|---|---|
| `evidence.csv` | Shareable | Redacted allowlist: month, timezone, scope, ordinals, quality, engine, effective bounds clamped to the month, counts, speeds, percentages, flags and the fixed explanation. No names, IDs, IPs, locations, tokens, labels, raw user strings or individual sample times. |
| `periods.csv` | Private | The evidence columns plus ISP, ASN, node, plan, first and last sample (UTC), and assignment and plan versions. The UI offers it only to users with write access. |
| `json`, `csv`, `pdf` | Private | Rows name ISPs and nodes. The PDF also has a period table. |

Both period CSVs list, per row, one `group` record with the row totals followed by its `period` records, numbered by `group` and `period` ordinals. Filter by `scope` before adding counts, or tests are counted twice. Some count cells can be empty. Every time is UTC, as the `timezone` column states. An engine or quality outside the closed vocabulary is rendered `unknown`; engines are `primary`, `ookla` or `librespeed`.

Plan and expected percentages compare measurements with plan or target values. They do not guarantee what the network or ISP delivers and do not prove availability.

### Rollback

Migrating down past migration 00044 drops the `isp_plan_versions` and `node_plan_assignments` tables and their triggers. Before migrating down, stop the affected reporting processes and confirm compatible backups exist for both tables. Roll back to the previous binary together with its matching earlier schema, because the current version still queries the dropped tables and reports that contain data can fail. Reapplying migration 00044 only seeds a new snapshot of the rows present then, so past versions cannot be restored without a compatible backup.

## Where
- UI: ISPs page, "Monthly report": month picker, preview table, Download CSV, Download PDF, Download evidence CSV (shareable) and, for users with write access, Download plan periods CSV (private).
- API: `GET /api/reports/monthly?month=2026-10&format=json|csv|pdf|periods.csv|evidence.csv&isp=<id>&engine=ookla` (signed-in owner; default month is the previous one; a future month is refused with 422).
- CSV is RFC 4180; a text cell that starts with `=`, `+`, `-` or `@` gets a leading `'` so a spreadsheet cannot run it.
- The PDF uses an embedded Noto Sans font, keeps Unicode names intact, wraps long values, and paginates the A4 landscape table.

## Scheduled e-mail
Set `SPEEDTEST_MONTHLY_REPORT_EMAIL=true` (default off) and configure the e-mail channel in Settings. On the first three days of each month (from 01:00 UTC on day 1) the centre sends a plain-text summary of the previous month with a sign-in link to the PDF. A 15-minute lease is renewed while a report is built and sent. Unsent months are kept oldest-first; an expired interrupted claim can be recovered after the send window, while ordinary failed attempts retry after five minutes only while the window remains open. A failure to persist the final sent state leaves the lease to expire, so an uncertain provider response can result in a later duplicate delivery. Sending does not use the alert queue, so quiet hours do not delay it.
