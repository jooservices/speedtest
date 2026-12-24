# Settings consumers

Every key in `SettingsInput` has a production reader outside the settings editor `ui/assets/js/pages/settings.js`. `TestAC4EverySettingsFieldHasAReader` in `internal/center/settings/settings_contract_test.go` pins each reader below and fails if a retired key returns to `SettingsInput`.

## Active keys

| Key | Reader | What it does |
|---|---|---|
| `theme` | `ui/assets/js/theme.js` | `s.theme === 'light'` selects the light theme. Any other value selects dark. |
| `language` | `ui/assets/js/app.js` | `ST.i18n.setLanguage(ST.settings().language \|\| 'en')` sets the UI language. |
| `range` | `ui/assets/js/pages/dashboard.js` | `ST.ranges[s.range]` sets the dashboard time window. |
| `units` | `ui/assets/js/store.js` | `state.settings.units` drives the speed formatters. |
| `timezone` | `ui/assets/js/store.js`, `internal/center/ownerapi/schedules.go` | `tz()` reads `state.settings.timezone` for display. `loadRules` reads it as the schedule quiet-hours timezone, default `UTC`. |
| `hour12` | `ui/assets/js/store.js` | `hour12: state.settings.hour12` sets the clock format. |
| `decimals` | `ui/assets/js/store.js` | `d = state.settings.decimals` sets formatter precision. |
| `retentionDays` | `internal/center/jobs/retention.go` | The retention job queries `key = 'retentionDays'`. |
| `geoAutoUpdate` | `internal/center/settings/geo.go` | `ReadGeoUpdaterSettings` decodes `geoAutoUpdate` from the `display` row and falls back to `defaults.GeoAutoUpdate`. `geoUpdaterSettings` in `cmd/center/compose.go` uses a store implementing `ReadGeoUpdaterSettings`. |
| `engine` | `internal/center/nodes/service.go`, `internal/center/agentapi/postgres.go` | Node creation snapshots it into `nodes.pending_default_engine` only when the node has no pinned server (`$12`, `server_id`, is NULL) and the stored value is a supported engine other than `ookla` (listed in `$19`). Every other node stores NULL, and a CHECK constraint limits the column to `librespeed`. The heartbeat update in `agentapi/postgres.go` clears that column on the first nonempty `engines` report and returns the consumed value. The node adopts `librespeed` only when the report lists it and `adoptDefaultEngineSQL` finds an untouched Ookla-only schedule in sync with its legacy mirror, no pinned server, no usage budget override and no stored results. Adoption preserves the enabled state of the node and schedule. An unsupported confirmation leaves the node on `ookla`. Missing or empty reports keep the column as is. The agent settings query no longer selects `engine`, so engine-only saves do not move schedule revisions or affect existing nodes. Validation accepts only `enginecap.FleetNames()`, the managed fleet filter. The Settings select in `ui/assets/js/pages/settings.js` is a static list (`ookla`, `librespeed`) and is not generated from `enginecap.FleetNames()`; server validation decides. The legacy agent engine capability is a separate concept and does not define these values. |
| `maxConcurrent` | `internal/center/ownerapi/schedules.go` | `loadRules` reads it with default `1` and accepts `1` to `5`. `schedules.Clashes(slots, rules.MaxConcurrent)` uses it to report schedule clashes. |
| `stagger` | `internal/center/ownerapi/schedules.go` | `loadRules` reads it with default `true` and `rulesView` exposes it. `ReplaceRules` respreads node offsets through `staggerOffsets` when stagger is on. |
| `quietStart` | `internal/center/agentapi/postgres.go`, `internal/center/ownerapi/schedules.go` | Delivered to agents by the agent settings query. `loadRules` reads it into `rules.Quiet.Start`. |
| `quietEnd` | `internal/center/agentapi/postgres.go`, `internal/center/ownerapi/schedules.go` | Delivered to agents by the agent settings query. `loadRules` reads it into `rules.Quiet.End`. |
| `notifyQuietStart` | `internal/center/notify/store.go` | `case "notifyQuietStart":` sets the notification quiet window start. |
| `notifyQuietEnd` | `internal/center/notify/store.go` | `case "notifyQuietEnd":` sets the notification quiet window end. |
| `notifyQuietTimezone` | `internal/center/notify/store.go` | `case "notifyQuietTimezone":` sets the notification quiet window timezone. |
| `notifyQuietCritical` | `internal/center/notify/store.go` | `case "notifyQuietCritical":` decides whether critical alerts bypass quiet hours, default `true`. |
| `centerUrl` | `internal/center/alerts/emit.go` | The `test_outcome_config` query reads `value->>'centerUrl'` from the `display` row into `config.CenterURL`. |
| `geoKey` | `internal/center/settings/geo.go` | `ReadGeoUpdaterSettings` selects the ciphertext by `keyGeoSecret` and decrypts it with `s.cipher.Decrypt`. The licence key is not exposed through the public settings API. `geoUpdaterSettings` in `cmd/center/compose.go` consumes it. |
| `notify` | `internal/center/notify/store.go` | `Channel` returns `view.Notify.Email`, `view.Notify.Telegram`, `view.Notify.Slack` or `view.Notify.Webhook`. |

## GeoLite2 updater settings

`geoUpdaterSettings` in `cmd/center/compose.go` wraps the store in `geo.StoredSettings` with `geo.EnvironmentSettings` as fallback. Without `APP_KEY` there is no settings store and the updater reads only `SPEEDTEST_GEOLITE2_LICENSE_KEY` and `SPEEDTEST_GEOLITE2_AUTO_UPDATE`. Before the first Settings save the environment values apply, with any stored key taking precedence over the environment key. Enrollment-key rotation can create the display row. The updater uses the shared engine preference to recognize a committed Settings save, including saves from earlier releases. After a save, `geoAutoUpdate` comes from the `display` row (default `defaults.GeoAutoUpdate`) and an empty stored key falls back to the environment key.

After a committed save that carries `geoKey`, establishes the first saved preferences or alters `geoAutoUpdate`, `PostgresStore` sends a non-blocking wake-up on `GeoUpdaterChanged`, a channel with one slot. Wake-ups are in-process, carry no values and coalesce: several saves before the updater runs produce one check, which reads current settings. Other center processes are not notified and see changes at their next weekly check (`geo.UpdateInterval`, seven days) or after a restart.

`RunDBIP` reads the same updater settings but receives no change signal. A key present at start ends the DB-IP loop; a key saved later skips DB-IP from its next tick on. `geoAutoUpdate` does not control DB-IP Lite; `SPEEDTEST_GEO_DBIP_AUTO_UPDATE` and `APP_ENV` do. See [geolocation](geolocation.md).

## Retired keys

These keys have no production reader and are not part of `SettingsInput`.

| Key | Earlier name collision |
|---|---|
| `geoProvider` | `telemetry.New(version).GeoProvider` is a telemetry function, not this preference. |
| `geoFallback` | None identified. |
| `defaultThreads` | The agent constant `DefaultThreads` is independent of this setting. |
| `serverMode` | None identified. |

## Compatibility for existing clients

- `PUT` and `PATCH` need the `If-Match` tag from the latest `GET`. A missing tag returns an `If-Match required` problem and a stale tag a stale problem; nothing is stored.
- `PUT` decodes the body with unknown fields disallowed. A top-level retired key returns HTTP 400 `Retired settings fields` whatever its value, including `null`. `errors` lists only the retired keys present, each with a fixed message; request values are not echoed. Any other unknown field returns HTTP 400 `Malformed request`. `store.Replace` evaluates `If-Match` only after decoding and validation, so a retired key is reported before a stale tag. Nothing is replaced.
- For `PATCH`, stale and missing `If-Match` checks take precedence over the retired-keys check. `PATCH` rejects `null` for every key, including retired keys, because a `null` cannot delete a stored value. A retired key with a non-null value returns HTTP 400 with the retired-keys problem. Nothing is replaced.
- Saving never overwrites a stored historical value. This holds for partial saves and for retired keys sent as `null`.
- Unknown and retired values do not enter the active public `Settings`.
- Existing saved keys are preserved. No further guarantee is made for older binaries.
- An older release may have stored an engine this one cannot run, such as `cloudflare`. It can sit in the shared `engine` row, in the `display` copy, or in both. `GET` then reports the configured default engine, or `ookla` when the default is not runnable either. Reading never rewrites stored rows, never moves the ETag, and never touches per-node engines or schedules. The next accepted `PUT` or `PATCH` stores the reported engine through the normal validated path, checked against the current `If-Match`. Sending an unsupported engine explicitly still returns HTTP 422 and stores nothing. No migration rewrites stored settings. Node creation snapshots only a supported engine other than `ookla`, so a node created while the row still holds `cloudflare` records no marker and stays on `ookla`. The migration that adds `nodes.pending_default_engine` has no backfill, so every node that existed before the upgrade keeps NULL, never adopts an engine from the setting and keeps its primary engine, schedules and revisions.
