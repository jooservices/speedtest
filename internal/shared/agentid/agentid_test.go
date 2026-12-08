package agentid

import (
	"runtime"
	"testing"
)

func TestCurrent(t *testing.T) {
	want := "speedtest-agent/1.2.3 (" + runtime.GOOS + "/" + runtime.GOARCH + ")"
	if got := Current("1.2.3"); got != want {
		t.Fatalf("Current(%q) = %q, want %q", "1.2.3", got, want)
	}
}

func TestParse(t *testing.T) {
	const display = "speedtest-agent/1.2.3"
	for _, tc := range []struct{ name, input, display, platform string }{
		{"legacy identifier without platform defaults to linux-amd64", display, display, "linux-amd64"},
		{"supported linux/arm64", display + " (linux/arm64)", display, "linux-arm64"},
		{"supported linux/amd64", display + " (linux/amd64)", display, "linux-amd64"},
		{"unsupported darwin/arm64", display + " (darwin/arm64)", display, ""},
		{"missing closing parenthesis", display + " (linux/arm64", display, ""},
		{"suffix without architecture", display + " (linux)", display, ""},
		{"unsupported linux architecture 386", display + " (linux/386)", display, ""},
		{"unsupported windows/amd64", display + " (windows/amd64)", display, ""},
		{"extra slash after architecture", display + " (linux/arm64/extra)", display, ""},
		{"trailing text after closing parenthesis", display + " (linux/arm64) trailing", display, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotDisplay, gotPlatform := Parse(tc.input)
			if gotDisplay != tc.display || gotPlatform != tc.platform {
				t.Errorf("Parse(%q) = (%q, %q), want (%q, %q)",
					tc.input, gotDisplay, gotPlatform, tc.display, tc.platform)
			}
		})
	}
}
