package engine

import "testing"

const observedBanner = "Speedtest by Ookla 1.2.0.84 (ea6b6773cf) Linux/x86_64-linux-musl"

func TestParseVersionBanner(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"observed", observedBanner + "\n", "1.2.0.84"},
		{"no newline", observedBanner, "1.2.0.84"},
		{"other tool", "OtherTool 1.2.0.84 (abc)", ""},
		{"empty", "", ""},
		{"no build", "Speedtest by Ookla 1.2.0.84", ""},
		{"unclosed build", "Speedtest by Ookla 1.2.0.84 (abc", ""},
		{"non-hex build", "Speedtest by Ookla 1.2.0.84 (xyz)", ""},
		{"non-numeric", "Speedtest by Ookla 1.x.0.1 (abc)", ""},
		{"three components", "Speedtest by Ookla 1.2.0 (abc)", ""},
		{"banner on second line", "noise\n" + observedBanner, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := parseVersionBanner([]byte(c.in)); got != c.want {
				t.Errorf("parseVersionBanner(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}
