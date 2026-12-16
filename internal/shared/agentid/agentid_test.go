package agentid

import (
	"runtime"
	"testing"
)

// AC1: the identifier carries the platform of the machine that built it, so the test may not pin
// one platform of its own.
func TestAC1CurrentNamesTheRuntimePlatform(t *testing.T) {
	want := "speedtest-agent/1.2.3 (" + runtime.GOOS + "/" + runtime.GOARCH + ")"
	if got := Current("1.2.3"); got != want {
		t.Fatalf("Current(%q) = %q, want %q", "1.2.3", got, want)
	}
}

type parseCase struct{ name, input, display, platform string }

const display = "speedtest-agent/1.2.3"

// AC2 and AC4: the six cases this package already had, unchanged, which is what makes the ticket a
// test-only change: the parser's behaviour is the same before and after it. The diff itself carries
// no production file, and that is recorded on the ticket as the reviewer's evidence.
func TestAC2AC4ParseKeepsTheExistingSixCases(t *testing.T) {
	runParseCases(t, []parseCase{
		{"legacy identifier without platform defaults to linux-amd64", display, display, "linux-amd64"},
		{"supported linux/arm64", display + " (linux/arm64)", display, "linux-arm64"},
		{"supported linux/amd64", display + " (linux/amd64)", display, "linux-amd64"},
		{"unsupported darwin/arm64", display + " (darwin/arm64)", display, ""},
		{"missing closing parenthesis", display + " (linux/arm64", display, ""},
		{"suffix without architecture", display + " (linux)", display, ""},
	})
}

// AC3: every unsupported or malformed suffix keeps the display before the suffix and reports no
// platform, so a node of an unknown platform is named in the interface and offered no update.
func TestAC3ParseRefusesUnsupportedAndMalformedSuffixes(t *testing.T) {
	runParseCases(t, []parseCase{
		{"unsupported linux architecture 386", display + " (linux/386)", display, ""},
		{"unsupported windows/amd64", display + " (windows/amd64)", display, ""},
		{"extra slash after architecture", display + " (linux/arm64/extra)", display, ""},
		{"trailing text after closing parenthesis", display + " (linux/arm64) trailing", display, ""},
	})
}

func runParseCases(t *testing.T, cases []parseCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotDisplay, gotPlatform := Parse(tc.input)
			if gotDisplay != tc.display || gotPlatform != tc.platform {
				t.Errorf("Parse(%q) = (%q, %q), want (%q, %q)",
					tc.input, gotDisplay, gotPlatform, tc.display, tc.platform)
			}
		})
	}
}
