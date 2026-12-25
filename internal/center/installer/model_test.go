package installer

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestProbeInputNormalize(t *testing.T) {
	tests := []struct {
		name string
		in   ProbeInput
		want string
		bad  bool
	}{
		{name: "trims host", in: ProbeInput{Host: " center.example.test ", Port: 22}, want: "center.example.test"},
		{name: "IPv4", in: ProbeInput{Host: "192.0.2.5", Port: 2200}, want: "192.0.2.5"},
		{name: "IPv6", in: ProbeInput{Host: "2001:db8::1", Port: 22}, want: "2001:db8::1"},
		{name: "empty", in: ProbeInput{Port: 22}, bad: true},
		{name: "invalid hostname", in: ProbeInput{Host: "bad host", Port: 22}, bad: true},
		{name: "bad port low", in: ProbeInput{Host: "node.example.test", Port: 0}, bad: true},
		{name: "bad port high", in: ProbeInput{Host: "node.example.test", Port: 65536}, bad: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := test.in.normalize()
			if test.bad {
				if !errors.Is(err, ErrInvalid) {
					t.Fatalf("normalize() error = %v, want ErrInvalid", err)
				}
				return
			}
			if err != nil || got.Host != test.want {
				t.Fatalf("normalize() = %+v, %v, want host %q", got, err, test.want)
			}
		})
	}
}

func TestSSHInputNormalize(t *testing.T) {
	valid := SSHInput{Host: "node.example.test", Port: 22, User: "agent_admin", Auth: "password", Secret: "ssh-secret"}
	if got, err := valid.normalize(); err != nil || got.Host != valid.Host {
		t.Fatalf("normalize(valid) = %+v, %v", got, err)
	}
	for name, input := range map[string]SSHInput{
		"bad username":     {Host: valid.Host, Port: 22, User: "bad user", Auth: "password", Secret: "secret"},
		"missing secret":   {Host: valid.Host, Port: 22, User: "root", Auth: "password"},
		"unsupported auth": {Host: valid.Host, Port: 22, User: "root", Auth: "keyboard", Secret: "secret"},
		"password NUL":     {Host: valid.Host, Port: 22, User: "root", Auth: "password", Secret: "bad\x00secret"},
		"sudo newline":     {Host: valid.Host, Port: 22, User: "root", Auth: "key", Secret: "key", SudoPassword: "bad\npassword"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := input.normalize(); !errors.Is(err, ErrInvalid) {
				t.Fatalf("normalize() error = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestFingerprintValidation(t *testing.T) {
	if !validFingerprint("SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA") {
		t.Fatal("valid SHA-256 fingerprint was rejected")
	}
	for _, value := range []string{"", "MD5:abc", "SHA256:short", "SHA256:!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!"} {
		if validFingerprint(value) {
			t.Errorf("validFingerprint(%q) = true", value)
		}
	}
}

func TestKeyedHashJSONProtectsCredentialRequests(t *testing.T) {
	input := InstallInput{
		ProbeID:     "00000000-0000-4000-8000-000000000001",
		Fingerprint: "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		SSH:         SSHInput{Host: "node.example.test", Port: 22, User: "root", Auth: "password", Secret: "low-entropy-password"},
	}
	one, err := keyedHashJSON([]byte("0123456789abcdef0123456789abcdef"), input)
	if err != nil {
		t.Fatal(err)
	}
	two, err := keyedHashJSON([]byte("fedcba9876543210fedcba9876543210"), input)
	if err != nil {
		t.Fatal(err)
	}
	changed := input
	changed.SSH.Secret = "different-password"
	three, err := keyedHashJSON([]byte("0123456789abcdef0123456789abcdef"), changed)
	if err != nil {
		t.Fatal(err)
	}
	if one == two || one == three {
		t.Fatal("the keyed request digest did not vary with its key or request")
	}
	if strings.Contains(one, input.SSH.Secret) || strings.Contains(one, "node.example.test") {
		t.Fatal("request digest contains request content")
	}
}

func TestProgressParsingAndFailureMessages(t *testing.T) {
	if stage, pct, ok := parseProgress("STP|verify|35"); !ok || stage != "verify" || pct != 35 {
		t.Fatalf("parseProgress() = %q, %v, %v", stage, pct, ok)
	}
	for _, line := range []string{"", "STP|unknown|1", "STP|verify|101", "STP|verify|nope", "STP|verify|NaN", "STP|verify|+Inf", "noise"} {
		if _, _, ok := parseProgress(line); ok {
			t.Errorf("parseProgress(%q) accepted invalid input", line)
		}
	}
	for _, stage := range []string{"connect", "detect", "download", "verify", "user", "enroll", "start", "heartbeat", "cleanup", "other"} {
		if generatedMessage(stage) == "" {
			t.Errorf("generatedMessage(%q) is empty", stage)
		}
	}
	for _, err := range []error{ErrHostKeyChange, ErrAuth, ErrSudo, ErrUnsupported, ErrDisconnect, ErrRemoteFailure} {
		message := messageForFailure(err, "download")
		if message == "" || strings.Contains(message, "ssh-secret") {
			t.Errorf("messageForFailure(%v) = %q", err, message)
		}
	}
}

func TestValidID(t *testing.T) {
	if !validID("00000000-0000-4000-8000-000000000043") {
		t.Fatal("valid UUID was rejected")
	}
	for _, value := range []string{"", "x0000000-0000-4000-8000-000000000043", "00000000-0000-0000-0000-00000000004g"} {
		if validID(value) {
			t.Errorf("validID(%q) = true", value)
		}
	}
}

// TestValidHost pins the host rules that decide whether a typed host is safe to hand to SSH, one named case per rule.
func TestValidHost(t *testing.T) {
	tests := []struct {
		name string
		host string
		want bool
	}{
		{"hostname with domain", "node.example.com", true},
		{"single label", "localhost", true},
		{"label with inner hyphen", "a-b.example.com", true},
		{"digits only label", "123.example.com", true},
		{"IPv4 address", "192.0.2.1", true},
		{"IPv6 address", "2001:db8::1", true},
		{"empty", "", false},
		{"255 bytes", strings.Repeat("a.", 127) + "a", true},
		{"256 bytes", strings.Repeat("a.", 127) + "aa", false},
		{"label of 63 bytes", strings.Repeat("a", 63) + ".com", true},
		{"label of 64 bytes", strings.Repeat("a", 64) + ".com", false},
		{"space", "bad host", false},
		{"tab", "bad\thost", false},
		{"carriage return", "bad\rhost", false},
		{"line feed", "bad\nhost", false},
		{"slash", "host/path", false},
		{"at sign", "user@host", false},
		{"backslash", `bad\host`, false},
		{"opening bracket", "[host", false},
		{"closing bracket", "host]", false},
		{"percent", "host%25", false},
		{"label starting with hyphen", "-a.example.com", false},
		{"label ending with hyphen", "a-.example.com", false},
		{"empty label inside", "a..example.com", false},
		{"trailing dot", "example.com.", false},
		{"underscore", "a_b.example.com", false},
		{"non ASCII letter", "é.example.com", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := validHost(tt.host); got != tt.want {
				t.Fatalf("validHost(%q) = %v, want %v", tt.host, got, tt.want)
			}
		})
	}
}

func TestCatalogPathValidation(t *testing.T) {
	long := "/" + strings.Repeat("a", maxCatalogPath-1)
	for _, value := range []string{"/a", "/opt/speedtest/list-1.0+x.json", "/opt/a..b/list", long} {
		if !validCatalogPath(value) {
			t.Errorf("validCatalogPath(%.40q) = false", value)
		}
	}
	for _, value := range []string{"", "/", "list.json", "/opt/../etc/list.json", "/..", "/opt/..", "/opt/my list.json", "/opt/list.json;id", "/opt/é.json", "/opt/list.json\n", long + "a"} {
		if validCatalogPath(value) {
			t.Errorf("validCatalogPath(%.40q) = true", value)
		}
	}
}

func TestInstallInputCatalogError(t *testing.T) {
	path, unsafe := "/opt/list.json", "../list.json"
	tests := []struct {
		name                  string
		value                 *string
		public, uninstall, ok bool
	}{
		{"public install with path", &path, true, false, true},
		{"public install absent or null", nil, true, false, false},
		{"public install unsafe path", &unsafe, true, false, false},
		{"public uninstall with path", &path, true, true, false},
		{"public uninstall absent", nil, true, true, true},
		{"private install with path", &path, false, false, false},
		{"private install absent", nil, false, false, true},
		{"private uninstall with path", &path, false, true, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := InstallInput{LibrespeedLocalJSON: test.value}.catalogError(test.public, test.uninstall)
			if (err == nil) != test.ok || (err != nil && !errors.Is(err, ErrInvalid)) {
				t.Fatalf("catalogError() = %v, want ok=%v", err, test.ok)
			}
		})
	}
}

func TestInstallInputWithoutCatalogKeepsRequestShape(t *testing.T) {
	type legacyInput struct {
		ProbeID     string   "json:\"probeId\""
		Fingerprint string   "json:\"fingerprint\""
		SSH         SSHInput "json:\"ssh\""
	}
	key := []byte("0123456789abcdef0123456789abcdef")
	input := InstallInput{ProbeID: "00000000-0000-4000-8000-000000000001", Fingerprint: "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", SSH: SSHInput{Host: "node.example.test", Port: 22, User: "root", Auth: "password", Secret: "secret"}}
	current, err := keyedHashJSON(key, struct {
		NodeID string
		Input  InstallInput
	}{"node", input})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := keyedHashJSON(key, struct {
		NodeID string
		Input  legacyInput
	}{"node", legacyInput{input.ProbeID, input.Fingerprint, input.SSH}})
	if err != nil {
		t.Fatal(err)
	}
	if current != stored {
		t.Fatal("an install without a catalog path changed its stored request hash")
	}
	raw, err := json.Marshal(input)
	if err != nil || strings.Contains(string(raw), "librespeed") {
		t.Fatalf("private payload = %s, %v", raw, err)
	}
	var decoded InstallInput
	if err := json.Unmarshal([]byte(`{"librespeedLocalJson":null}`), &decoded); err != nil || decoded.LibrespeedLocalJSON != nil {
		t.Fatalf("null path decoded as %v, %v", decoded.LibrespeedLocalJSON, err)
	}
	path := "/opt/list.json"
	input.LibrespeedLocalJSON = &path
	if raw, err = json.Marshal(input); err != nil || !strings.Contains(string(raw), `"librespeedLocalJson":"/opt/list.json"`) {
		t.Fatalf("public payload = %s, %v", raw, err)
	}
}

func TestConfigPayloadAndCatalogStage(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000043"
	base := "INSTALL_ID=" + id + "\nCENTER_URL_B64=" + encode("https://center.test") + "\nNODE_NAME_B64=" + encode("node") + "\n"
	if got := string(configPayload(id, "https://center.test", "node", nil)); got != base {
		t.Fatalf("private config = %q, want the original keys only", got)
	}
	path := "/opt/speedtest/list-1.0+x.json"
	got := string(configPayload(id, "https://center.test", "node", &path))
	if got != base+"PUBLIC_PROFILE=1\nLIBRESPEED_LOCAL_JSON_B64="+encode(path)+"\n" || strings.Contains(got, path) {
		t.Fatalf("public config = %q", got)
	}
	assertCatalogStageMessages(t)
}

func assertCatalogStageMessages(t *testing.T) {
	t.Helper()
	if stage, pct, ok := parseProgress("STP|catalog|12"); !ok || stage != "catalog" || pct != 12 {
		t.Fatalf("parseProgress() = %q, %v, %v", stage, pct, ok)
	}
	if generatedMessage("catalog") == generatedMessage("other") || stageFailureMessage("catalog") == stageFailureMessage("other") {
		t.Fatal("the catalog stage has no message of its own")
	}
	if messageForFailure(ErrRemoteFailure, "catalog") != stageFailureMessage("catalog") || strings.Contains(stageFailureMessage("catalog"), "/") {
		t.Fatal("the catalog failure message is not generic")
	}
}
