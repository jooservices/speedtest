package settings

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/jooservices/speedtest/internal/shared/enginecap"
)

func TestAC1SettingsEngineMatchesAgentEngines(t *testing.T) {
	for _, name := range enginecap.FleetNames() {
		assertAcceptedEngine(t, name)
	}
	for _, name := range []string{"", "cloudflare", "speedtestcli", "fast.com"} {
		assertRejectedEngine(t, name)
	}
	assertSettingsEngineOptions(t)
}

func assertAcceptedEngine(t *testing.T, name string) {
	t.Helper()
	input := validInput()
	input.Engine = name
	if err := Validate(input); err != nil {
		t.Errorf("Validate(engine=%q) = %v, want nil", name, err)
	}
}

func assertRejectedEngine(t *testing.T, name string) {
	t.Helper()
	input := validInput()
	input.Engine = name
	err := Validate(input)
	var validation *ValidationError
	if !errors.As(err, &validation) {
		t.Fatalf("Validate(engine=%q) = %v, want validation error", name, err)
	}
	message := strings.Join(validation.Fields["engine"], " ")
	want := "must be one of " + strings.Join(enginecap.FleetNames(), " or ")
	if message != want {
		t.Errorf("engine error = %q, want %q", message, want)
	}
}

func assertSettingsEngineOptions(t *testing.T) {
	t.Helper()
	got := settingsEngineValues(t)
	want := enginecap.FleetNames()
	sort.Strings(got)
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Settings engine options = %q, want %q", got, want)
	}
}

// settingsEngineValues returns the option values of the Settings engine select.
func settingsEngineValues(t *testing.T) []string {
	t.Helper()
	page, err := os.ReadFile("../../../ui/assets/js/pages/settings.js")
	if err != nil {
		t.Fatal(err)
	}
	_, control, ok := strings.Cut(string(page), "tr('Speed test program')")
	if !ok {
		t.Fatal("Settings engine control not found")
	}
	_, options, ok := strings.Cut(control, "U.select([")
	if !ok {
		t.Fatal("Settings engine select not found")
	}
	options, _, ok = strings.Cut(options, "]")
	if !ok {
		t.Fatal("Settings engine options not terminated")
	}
	var values []string
	for _, part := range strings.Split(options, "value: '")[1:] {
		value, _, _ := strings.Cut(part, "'")
		values = append(values, value)
	}
	return values
}

// settingsReader pins production reads of one stored setting. Every proof must
// occur in file; runs of whitespace are collapsed so gofmt alignment is ignored.
type settingsReader struct {
	file   string
	proofs []string
}

// settingsEditor writes settings, so a match there would only prove self-reference.
const settingsEditor = "ui/assets/js/pages/settings.js"

// retiredSettingsKeys have no production reader and must stay out of SettingsInput.
var retiredSettingsKeys = []string{"geoProvider", "geoFallback", "defaultThreads", "serverMode"}

func settingsReaders() map[string]settingsReader {
	const (
		store     = "ui/assets/js/store.js"
		schedules = "internal/center/ownerapi/schedules.go"
		agentAPI  = "internal/center/agentapi/postgres.go"
		notify    = "internal/center/notify/store.go"
		geo       = "internal/center/settings/geo.go"
	)
	// The agent settings query still delivers quiet hours, but no longer the engine.
	agentRead := []string{"FROM settings WHERE key IN ('quietStart','quietEnd',"}
	// The fleet engine is snapshotted once, when a node is created, and only for
	// an unpinned node (the typed server_id parameter is NULL). The guard checks the
	// settings read that feeds pending_default_engine, not a parameter position. The
	// pending marker compares against the build-profile default (the same parameter
	// that initializes primary_engine), so the default never queues a redundant adoption.
	// Engine-only saves never reach existing nodes.
	nodeCreate := "internal/center/nodes/service.go"
	engineSnapshot := []string{
		"binding_source_ip,note,primary_engine,pending_default_engine)",
		"(SELECT value#>>'{}' FROM settings WHERE key='engine' AND $",
		"::integer IS NULL",
		"AND value#>>'{}'<>$",
		"::text AND value#>>'{}'=ANY(",
	}
	ruleRead := "var ruleKeys = []string{\"stagger\", \"maxConcurrent\""
	return map[string]settingsReader{
		"theme":               {"ui/assets/js/theme.js", []string{"var t = s.theme === 'light' ? 'light' : 'dark';"}},
		"language":            {"ui/assets/js/app.js", []string{"ST.i18n.setLanguage(ST.settings().language || 'en');"}},
		"range":               {"ui/assets/js/pages/dashboard.js", []string{"P = ST.ranges[s.range]"}},
		"units":               {store, []string{"var u = state.settings.units"}},
		"timezone":            {store, []string{"function tz() { var t = state.settings.timezone;"}},
		"hour12":              {store, []string{"hour12: state.settings.hour12"}},
		"decimals":            {store, []string{"d = state.settings.decimals"}},
		"retentionDays":       {"internal/center/jobs/retention.go", []string{"FROM settings WHERE key = 'retentionDays' AND value IS NOT NULL"}},
		"geoAutoUpdate":       {geo, []string{"AutoUpdate *bool `json:\"geoAutoUpdate\"`", "autoUpdate = *stored.AutoUpdate"}},
		"engine":              {nodeCreate, engineSnapshot},
		"maxConcurrent":       {schedules, []string{ruleRead, "case \"maxConcurrent\":", "rules.MaxConcurrent = n", "schedules.Clashes(slots, rules.MaxConcurrent)"}},
		"stagger":             {schedules, []string{ruleRead, "case \"stagger\":", "_ = json.Unmarshal(raw, &rules.Stagger)"}},
		"quietStart":          {agentAPI, agentRead},
		"quietEnd":            {agentAPI, agentRead},
		"notifyQuietStart":    {notify, []string{"case \"notifyQuietStart\":"}},
		"notifyQuietEnd":      {notify, []string{"case \"notifyQuietEnd\":"}},
		"notifyQuietTimezone": {notify, []string{"case \"notifyQuietTimezone\":"}},
		"notifyQuietCritical": {notify, []string{"case \"notifyQuietCritical\":"}},
		"centerUrl":           {"internal/center/alerts/emit.go", []string{"value->>'centerUrl' FROM settings WHERE key='display'"}},
		"geoKey":              {geo, []string{"keyDisplay, keyGeoSecret).Scan(&display, &encrypted)", "s.cipher.Decrypt(encrypted)"}},
		"notify":              {notify, []string{"return view.Notify.Email, true", "return view.Notify.Telegram, true", "return view.Notify.Slack, true", "return view.Notify.Webhook, true"}},
	}
}

func TestAC4EverySettingsFieldHasAReader(t *testing.T) {
	keys := settingsInputKeys()
	assertRetiredKeysAbsent(t, keys)
	for _, problem := range readerProblems(keys, settingsReaders(), repoSource) {
		t.Error(problem)
	}
}

func TestAC4ReaderCheckNegativeControls(t *testing.T) {
	readers := map[string]settingsReader{"theme": {"theme.js", []string{"s.theme === 'light'"}}}
	present := func(string) (string, error) { return "var t = s.theme  ===\n\t'light';", nil }
	removed := func(string) (string, error) { return "var t = 'dark';", nil }
	cases := []struct {
		name   string
		keys   []string
		source func(string) (string, error)
		want   string
	}{
		{"current reader passes", []string{"theme"}, present, ""},
		{"missing field reader", []string{"theme", "newField"}, present, `settings field "newField" is stored but has no declared production reader`},
		{"stale field", nil, present, `stale reader declared for "theme"`},
		{"removed reader", []string{"theme"}, removed, `reader for "theme" is gone from theme.js`},
	}
	for _, tc := range cases {
		got := strings.Join(readerProblems(tc.keys, readers, tc.source), "\n")
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: problems = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestAC4AgentSettingsQueryOmitsEngine keeps the fleet default engine out of the
// agent configuration, so saving it cannot change existing nodes or move revisions.
func TestAC4AgentSettingsQueryOmitsEngine(t *testing.T) {
	text, err := repoSource("internal/center/agentapi/postgres.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "FROM settings WHERE key IN ('quietStart','quietEnd',") {
		t.Fatal("agent settings query for quiet hours not found")
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "FROM settings WHERE key IN (") && strings.Contains(line, "'engine'") {
			t.Errorf("agent settings query reads the fleet engine again: %s", strings.TrimSpace(line))
		}
	}
}

func settingsInputKeys() []string {
	inputType := reflect.TypeOf(SettingsInput{})
	keys := make([]string, 0, inputType.NumField())
	for i := 0; i < inputType.NumField(); i++ {
		keys = append(keys, strings.Split(inputType.Field(i).Tag.Get("json"), ",")[0])
	}
	return keys
}

func assertRetiredKeysAbsent(t *testing.T, keys []string) {
	t.Helper()
	for _, key := range keys {
		for _, retired := range retiredSettingsKeys {
			if key == retired {
				t.Errorf("retired setting %q is back in SettingsInput", key)
			}
		}
	}
}

func repoSource(file string) (string, error) {
	data, err := os.ReadFile(filepath.Join("../../..", filepath.FromSlash(file)))
	return string(data), err
}

// readerProblems requires the SettingsInput keys and the declared readers to be
// the same set, and every declared reader to still be present in its file.
func readerProblems(keys []string, readers map[string]settingsReader, source func(string) (string, error)) []string {
	var problems []string
	declared := make(map[string]bool, len(keys))
	for _, key := range keys {
		declared[key] = true
		if problem := fieldReaderProblem(key, readers, source); problem != "" {
			problems = append(problems, problem)
		}
	}
	for key := range readers {
		if !declared[key] {
			problems = append(problems, fmt.Sprintf("stale reader declared for %q, which SettingsInput does not have", key))
		}
	}
	sort.Strings(problems)
	return problems
}

func fieldReaderProblem(key string, readers map[string]settingsReader, source func(string) (string, error)) string {
	reader, ok := readers[key]
	if !ok {
		return fmt.Sprintf("settings field %q is stored but has no declared production reader", key)
	}
	if reader.file == settingsEditor || len(reader.proofs) == 0 {
		return fmt.Sprintf("reader for %q must be a production read outside the settings editor", key)
	}
	text, err := source(reader.file)
	if err != nil {
		return fmt.Sprintf("read %s for %q: %v", reader.file, key, err)
	}
	for _, proof := range reader.proofs {
		if !strings.Contains(collapseSpace(text), collapseSpace(proof)) {
			return fmt.Sprintf("reader for %q is gone from %s: %q", key, reader.file, proof)
		}
	}
	return ""
}

func collapseSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
