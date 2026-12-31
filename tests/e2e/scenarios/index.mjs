// Scenarios: numbered test cases. Each names what it proves (covers) and is a short script of suites and steps.
// Order matters: scenarios share one seeded center, so ones that change the whole fleet or the password come last.
export function scenarios({ T, S }) {
  return [
    { id: 'SC-AUTH-01', area: 'auth', title: 'signing in needs the right password', covers: 'sign-in rules, hidden menu before sign-in', run: S.auth.signInRules },

    { id: 'SC-DASH-01', area: 'dashboard', title: 'the dashboard shows the seeded fleet', covers: 'fleet tiles, node cards, IP change count', run: S.dashboard.showsFleet },
    { id: 'SC-DASH-02', area: 'dashboard', title: 'the comparison chart offers every metric, table view and node toggle', covers: 'dashboard compare card', run: S.dashboard.compareConnections },
    { id: 'SC-DASH-03', area: 'dashboard', title: 'dashboard shortcuts lead to the right pages and dialogs', covers: 'navigation links, add node, run all', run: S.dashboard.shortcuts },
    { id: 'SC-DASH-04', area: 'dashboard', title: 'the time range in the top bar drives the pages', covers: 'time range', run: S.dashboard.timeRange },
    { id: 'SC-DASH-05', area: 'dashboard', title: 'rate-limited tests stay visible and do not distort success rates', covers: 'dashboard KPI, Statistics table and node detail for mixed and all-rate-limited API data; keyboard/touch navigation and responsive dashboard count', run: S.dashboard.rateLimitedCount },
    { id: 'SC-DASH-06', area: 'dashboard', title: 'the period comparison recovers after a temporary failure', covers: 'comparison error state and refresh retry', run: S.dashboard.comparisonRecoversFromFailure },
    { id: 'SC-DASH-07', area: 'dashboard', title: 'KPI values and previous-period deltas use exact values and directions', covers: 'download, upload, latency, success and IP change values; zero IP baseline', run: S.dashboard.comparesExactKpis },
    { id: 'SC-DASH-08', area: 'dashboard', title: 'Enter opens a node card and its Run button without activating both', covers: 'node card and nested Run keyboard behavior', run: S.dashboard.keyboardCardDoesNotCatchRunEnter },
    { id: 'SC-DASH-09', area: 'dashboard', title: 'delayed comparison success and failure preserve node edits and focus', covers: 'stale dashboard responses after navigation', run: S.dashboard.delayedComparisonKeepsNodeEdit },
    { id: 'SC-DASH-10', area: 'dashboard', title: 'result rows open details by row and by named keyboard action', covers: 'dashboard result table row and link actions', run: S.dashboard.dashboardResultActions },
    { id: 'SC-DASH-11', area: 'dashboard', title: 'dashboard alerts can be acknowledged in demo mode', covers: 'dashboard alert acknowledge action', run: S.dashboard.dashboardAlertCanBeAcknowledgedInDemo },

    { id: 'SC-QA-01', area: 'quality', title: 'every page draws real data without console errors', covers: 'all routes', run: S.quality.everyPageDraws },
    { id: 'SC-QA-02', area: 'quality', title: 'every page holds its layout at 390, 768 and 1440 px in both themes', covers: 'responsive layout, themes', run: S.quality.layoutHolds },
    { id: 'SC-QA-03', area: 'quality', title: 'controls have names and the keyboard reaches them on every page', covers: 'accessibility basics', run: S.quality.accessibility },
    { id: 'SC-QA-04', area: 'quality', title: 'the theme switch persists', covers: 'theme preference stored on the center', run: S.quality.themeSwitch },
    { id: 'SC-QA-05', area: 'quality', title: 'on a phone the top bar fits one row and remaining actions work in the menu', covers: '390 px top bar, active-node status, theme and sign out menu actions, download icon', run: S.quality.phoneTopBar },
    { id: 'SC-QA-06', area: 'quality', title: 'dashboard and Statistics explain sparse trends and expected lines stay visible', covers: 'zero, one, two and three measurements; engine/node filtering; hidden series; empty and populated expected-speed lines', run: S.nodes.sparseTrendsExplainThreshold },
    { id: 'SC-QA-07', area: 'quality', title: 'Statistics counts plotted buckets for sparse trends in demo and API modes', covers: 'three samples in one bucket and five samples in two buckets in both modes', run: S.nodes.sparseWarningsCountBuckets },
    { id: 'SC-QA-08', area: 'quality', title: 'shared UI helpers apply attributes and keep copy and overlay actions operable', covers: 'dataset, node tag, clipboard fallback, modal close and drawer close', run: S.quality.sharedUiActionsAreOperable },
    { id: 'SC-QA-09', area: 'quality', title: 'keyboard focus stays in the active alert editor and returns to Edit', covers: 'Tab and Shift+Tab, draft cancellation without writes, keyboard redraw, focus after rename and save, nested confirmation, Close and backdrop, English and Vietnamese at 390/768/1440 px in both themes', run: S.quality.modalKeyboardFocus },
    { id: 'SC-QA-10', area: 'quality', title: 'the translated active node status fits its sidebar label', covers: 'text and icon bounds, keyboard access to theme and sign out, mobile menu navigation at 390 and 768 px and desktop at 1440 px in both languages and themes', run: S.quality.sidebarStatus },

    { id: 'SC-NODE-01', area: 'nodes', title: 'the node list opens by keyboard and Enter on Run does not open its row', covers: 'nodes list, detail, row keyboard navigation, nested Run action', run: S.nodes.listSortsAndOpens },
    { id: 'SC-NODE-11', area: 'nodes', title: 'the node list shows download and upload against the expected speed', covers: 'nodes list upload column', run: S.nodes.listShowsUpload },
    { id: 'SC-NODE-12', area: 'nodes', title: 'a sparse speed chart explains the data limit and expected speeds', covers: 'sparse chart note and expected download/upload references', run: S.nodes.sparseChartShowsReference },
    { id: 'SC-NODE-07', area: 'nodes', title: 'the node list is a list of cards on a phone', covers: 'mobile layout without sideways scrolling', run: S.nodes.cardsOnPhone },
    { id: 'SC-NODE-02', area: 'nodes', title: 'the add-node wizard refuses incomplete and duplicate input', covers: 'wizard validation', run: S.nodes.wizardValidation },
    { id: 'SC-NODE-03', area: 'nodes', title: 'node settings validate, save and refuse a duplicate name', covers: 'node edit', run: S.nodes.detailAndSettings },
    { id: 'SC-NODE-08', area: 'nodes', title: 'a published release enables the agent update action', covers: 'release manifest, owner indicator, update command', run: S.nodes.publishedUpdate },
    { id: 'SC-NODE-04', area: 'nodes', title: 'a node can be paused and resumed', covers: 'pause/resume', run: S.nodes.pauseAndResume },

    { id: 'SC-RES-01', area: 'results', title: 'results can be filtered, opened and exported', covers: 'results filter, detail, CSV export, bounded summary bootstrap and activity page 1001', run: async () => { await S.results.AC1_AC2_AC3_AC4_pagedHistory(); await S.results.AC3_staleResults(); await S.results.AC3_lateAfterNavigation(); await S.results.AC4_demoParity(); await S.results.filterOpenExport(); await S.results.boundedBootstrapAndActivity(); } },
    { id: 'SC-RES-02', area: 'results', title: 'results sort, page and filter by node and speed', covers: 'results sorting, paging, chips', run: S.results.sortPageAndChips },
    { id: 'SC-RES-03', area: 'results', title: 'failed results show a short failure-class chip', covers: 'JOOST-73 failureClass reason chip on Results', run: S.results.failureClassChip },

    { id: 'SC-STAT-01', area: 'statistics', title: 'statistics show the center figures', covers: '/api/stats summary on the page', run: S.statistics.summaryMatchesApi },
    { id: 'SC-STAT-02', area: 'statistics', title: 'every statistics control works', covers: 'metric tabs, chips, combined total, table, heat map, range', run: S.statistics.everyControl },
    { id: 'SC-STAT-03', area: 'statistics', title: 'analytics filters, percentiles, weekly comparison, heatmap and event cap work', covers: 'center percentile and week figures, ISP filter across every statistics request, empty heatmap, accessible cells, 500-event list/status semantics', run: S.statistics.analyticsFiltersEventsAndHeatmap },
    { id: 'SC-STAT-04', area: 'statistics', title: 'demo analytics match and remote errors can be retried', covers: 'demo percentile/week parity and numeric-epoch event marker positions/types, retry after events endpoint failure, 390/768/1440 layout in both themes', run: S.statistics.demoParityAndRetry },
    { id: 'SC-STAT-05', area: 'statistics', title: 'demo statistics explain excluded rate-limited tests', covers: 'demo Statistics table and node detail show mixed and all-rate-limited counts', run: S.statistics.demoRateLimitExclusions },
    { id: 'SC-STAT-06', area: 'statistics', title: 'statistics explains an API failure and recovers after retry', covers: 'remote statistics failure callback and reload recovery', run: S.statistics.unavailableTrendExplainsRetry },

    { id: 'SC-IP-01', area: 'ip', title: 'the map, lookup and address details work', covers: 'map, lookup, details', run: S.network.mapLookupAndDetails },
    { id: 'SC-IP-02', area: 'ip', title: 'the IP page filters by node and lists address changes', covers: 'node filter, change timeline', run: S.network.filterAndHistory },

    { id: 'SC-ISP-01', area: 'isps', title: 'the ISP page lists providers and supports compare and filters', covers: 'ISP list, trend, compare, results isps filter', run: S.isps.listAndCompare },
    { id: 'SC-ISP-02', area: 'isps', title: 'ISP filters stay local to Results, Statistics and Alerts', covers: 'multi-ISP predicates, clear filters, dashboard snapshot, map and full exports', run: S.isps.filtersStayPageScopedAndClear },
    { id: 'SC-ISP-03', area: 'isps', title: 'ISP plan defaults update while explicit speeds stay fixed', covers: 'plan assignment, equal and different speed overrides, later plan edits', run: S.isps.planDefaultsPreserveOverrides },
    { id: 'SC-ISP-04', area: 'isps', title: 'the monthly ISP report previews known metrics and downloads Unicode CSV and PDF', covers: 'JOOST-79 known monthly data, preview metrics, validation, month picker, out-of-order month responses, CSV and PDF downloads, JOOST-251 partial cutoff, unknown ISP, capped gap, late result and repeated English/Vietnamese evidence', run: S.isps.monthlyReport },
    { id: 'SC-ISP-05', area: 'isps', title: 'late ISP responses cannot replace the current page', covers: 'JOOST-130 stale ISP success and failure after navigation', run: S.isps.lateListResponseCannotReplaceNewPage },
    { id: 'SC-ISP-06', area: 'isps', title: 'late ISP responses cannot replace a refreshed ISP page', covers: 'JOOST-130 stale ISP success and failure after refresh of the same route', run: S.isps.lateListResponseCannotReplaceRefreshedPage },

    { id: 'SC-ENG-01', area: 'engines', title: 'a second installed engine has an independent saved schedule', covers: 'JOOST-71 capabilities, enable/disable, 60-minute default and persistence', run: S.engines.enableSecondEngine },
    { id: 'SC-ENG-02', area: 'engines', title: 'the engine selector filters charts, results and statistics', covers: 'JOOST-71 engine-isolated views and empty states', run: S.engines.selectEngine },
    { id: 'SC-ENG-03', area: 'engines', title: 'a LibreSpeed-only node replaces its missing primary only after confirmation', covers: 'JOOST-226 cancellation, one save, retained history and pin, reloaded schedule', run: S.engines.replaceUnavailableEngine },

    { id: 'SC-SCH-01', area: 'schedules', title: 'schedules are saved on the center', covers: 'interval, stagger, quiet hours', run: S.schedules.intervalStaggerQuietHours },
    { id: 'SC-SCH-02', area: 'schedules', title: 'per-node schedule controls and global rules work', covers: 'offset, active switch, run now, overlap rule, concurrency', run: S.schedules.perNodeControls },

    { id: 'SC-ALR-01', area: 'alerts', title: 'alert rules can be created, edited, switched and deleted', covers: 'alert rule lifecycle, empty threshold, zero and streak limits', run: S.alerts.ruleLifecycle },
    { id: 'SC-ALR-02', area: 'alerts', title: 'alert rules are validated and every rule type is offered', covers: 'all eight migration rules, IP-change creation, bilingual offline and IP-change editing, 390px rule layout, persisted switches and reversed completion after rejection', run: S.alerts.ruleValidationAndTypes },
    { id: 'SC-ALR-03', area: 'alerts', title: 'alerts can be acknowledged, reopened and filtered', covers: 'ack, reopen, ack all, filters', run: S.alerts.activityAcknowledge },

    { id: 'SC-SET-01', area: 'settings', title: 'preferences are saved and survive a reload', covers: 'decimals, units, time zone, 12-hour, range, theme', run: S.settings.preferences },
    { id: 'SC-I18N-01', area: 'settings', title: 'AC1/AC3 language selection persists across reload and restores after a failed save', covers: 'saved language, document language, Vietnamese bandwidth date and number, translated save failure', run: S.settings.languagePreference },
    { id: 'SC-I18N-02', area: 'settings', title: 'AC1 Vietnamese is selected, survives a reload and leaves no dictionary phrase in English on any page', covers: 'saved language after reload; every page, node detail tab and settings tab checked for visible text, aria-label, title or placeholder that still reads as an English dictionary phrase; the owner own data and the allowed units and product names are cut out first, so an English string with no dictionary entry, and a dictionary phrase that itself contains one of the owner own strings, are not detected (the rule and its limits are unit tested in tests/e2e/left-over-english.test.mjs)', run: S.i18n.noEnglishLeft },
    { id: 'SC-I18N-03', area: 'settings', title: 'AC2 no axe WCAG 2.2 AA violation on any page in English or Vietnamese', covers: 'axe on every page and settings tab in both languages', run: S.i18n.axeInBothLanguages },
    { id: 'SC-I18N-04', area: 'settings', title: 'AC1 owner data is shown and stored unchanged in Vietnamese', covers: 'a node name and label made of English words the dictionary knows stay verbatim in the center, in the database and in the first matching occurrence on Nodes, Dashboard, Results and Schedules; other pages that show node names are not checked here', run: S.i18n.ownerDataUnchanged },
    { id: 'SC-SET-02', area: 'settings', title: 'speed test and location settings are kept; provider budgets are visible and keys stay write-only', covers: 'engine, location, provider enabled state and daily usage', run: S.settings.engineAndLocation },
    { id: 'SC-SET-03', area: 'settings', title: 'notification secrets are write-only and encrypted', covers: 'secrets', run: S.settings.notificationSecrets },
    { id: 'SC-SET-04', area: 'settings', title: 'a test notification reaches the configured channel', covers: 'webhook test, unset channel refused, shared Telegram uncertain outcome shown without claiming failure', run: S.settings.notificationTest },
    { id: 'SC-SET-09', area: 'settings', title: 'AC1 notification events and templates can be configured globally and per node', covers: 'event catalog toggles, quality consecutive-test threshold, per-node override, template editor, live preview and reset', run: S.settings.notificationEventCatalog },
    { id: 'SC-SET-07', area: 'settings', title: 'notification quiet hours are saved as a complete window', covers: 'quiet hours for messages, critical exemption', run: S.settings.notificationQuietHours },
    { id: 'SC-SET-05', area: 'settings', title: 'retention and the full exports work', covers: 'retention, CSV and JSON export', run: S.settings.dataRetentionAndExport },
    { id: 'SC-SET-11', area: 'settings', title: 'bandwidth budgets show the warning on the dashboard', covers: 'budget setup, persisted global limit, 80 percent warning, removal', run: S.settings.bandwidthBudgets },
    { id: 'SC-SET-06', area: 'settings', title: 'the enrolment key is shown once', covers: 'enrolment key rotation', run: S.settings.enrolmentKeyShownOnce },
    { id: 'SC-SET-10', area: 'settings', title: 'API access tokens are issued once, authorize scoped calls and can be revoked', covers: 'token creation, digest storage, bearer auth without cookies or CSRF, scope enforcement, installation event stream revalidation, revocation', run: S.settings.apiTokenCanBeCreatedUsedAndRevoked },

    // Adds a real agent and a node; the removal scenario below deletes it again.
    { id: 'SC-NODE-05', area: 'nodes', title: 'a node is added with the install command, reports and recovers from provider limits', covers: 'wizard, 60-minute default, real agent enrolment/sync, test-success and manual notifications, rule failure/recovery delivery, node offline/online recovery with downtime, rate-limit classification and restart backoff', run: S.nodes.addWithCommandAndRunTest },
    { id: 'SC-NODE-09', area: 'nodes', title: 'server discovery, per-engine pinning and automatic fallback work', covers: 'captured LibreSpeed v1.0.14 list format, successful JSON null for an unavailable pinned server, same-host endpoint identity, per-engine catalog pin, fallback warning and history/detail mismatch', run: S.nodes.discoverPinAndFallback },
    { id: 'SC-NODE-06', area: 'nodes', title: 'a node can be removed from the dashboard', covers: 'node removal', run: () => S.nodes.removeFromDashboard('E2E-1') },

    { id: 'SC-SET-08', area: 'settings', title: 'the activity log lists owner changes without secrets', covers: 'audit log, filter, no secrets', run: S.settings.activityLog },
    { id: 'SC-SET-12', area: 'settings', title: 'AC1/AC2 delivery history filters, pages and exposes safe details accessibly', covers: 'authenticated sent/failed/submitted/uncertain deliveries, newest-first paging, status/channel filters, loading/empty/error states, text-only failure details, keyboard pagination, 390/768 layouts in both themes', run: S.settings.deliveryHistory },
    { id: 'SC-SET-13', area: 'settings', title: 'AC2 the Settings tab strip shows when more tabs continue', covers: '390px overflow fades in both themes and 1440px fit hides the fade', run: S.settings.tabsShowOverflow },

    { id: 'SC-VIEW-01', area: 'viewers', title: 'the owner can add, reject and remove a viewer', covers: 'create viewer, duplicate e-mail 409, remove viewer', run: S.viewers.ownerManagesViewers },
    { id: 'SC-VIEW-02', area: 'viewers', title: 'a viewer sees data and no control that changes it', covers: 'dashboard, nodes, results, statistics, IP, ISPs, schedules, alerts, password-only settings, signed-in role', run: S.viewers.viewerReadsWithoutWriting },

    { id: 'SC-AUTH-02', area: 'auth', title: 'the owner can change the password', covers: 'change password, old password refused, new one works', run: () => S.auth.changePassword('a brand new passphrase 2026') },
    { id: 'SC-AUTH-04', area: 'auth', title: 'two-factor sign-in can be turned on, used and turned off', covers: 'authenticator setup, code at sign-in, recovery code once, turn off', run: () => S.auth.twoFactor(process.env.E2E_ONLY ? undefined : 'a brand new passphrase 2026') },
    { id: 'SC-AUTH-03', area: 'auth', title: 'signing out ends the session', covers: 'sign out, API refuses visitor', run: S.auth.signOutEndsSession },
    { id: 'SC-NODE-10', area: 'nodes', title: 'demo-mode nodes start with a 60-minute schedule and zero offset', covers: 'demo wizard, new-node default, schedules display', run: S.nodes.demoNodeDefault },
  ];
}
