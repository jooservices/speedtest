# Flaky tests

| Test | Symptom | Cause | Mitigation | Date |
| --- | --- | --- | --- | --- |
| `TestAgentIngestionLoad1000PerMinuteIntegration` | Measured center CPU varies around its 5% limit (about 4.7–5.05%). | CPU noise on a busy shared machine can move the measurement across the narrow limit. | Run it alone when machine load is below 6 and retry once. Treat a quiet measurement above 5.5% as a regression; do not raise the test limit. | 2026-11-12 |
| E2E scenario `SC-NODE-05` | Back-off timing can make the scenario outcome timing-sensitive. | The scenario depends on the back-off window elapsing before its assertion. | Use the fixed 90-second back-off window for this scenario. | 2026-11-12 |
| `TestPinnedServerEngineTimeoutRetriesWithBoundedAutomaticRun` | The automatic retry also timed out in 2 of 250 race runs during integration at `e8e339d6`. | The stub shared a 25 ms engine limit across both calls. The two failed retries returned from `cmd.Start` in 0.776 and 1.034 ms but completed after 276.728 and 121.870 ms. Startup alone did not explain the failures. | Keep the pinned process at 25 ms. Use the existing 250 ms caller limit for the automatic attempt and print the fixture with the shell built-in. Check the timeout, both argument lists and the automatic result. | 2026-12-18 |
