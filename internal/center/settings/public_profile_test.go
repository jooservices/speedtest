//go:build speedtest_public

package settings

import "testing"

func TestPublicSettingsAllowOnlyLibreSpeed(t *testing.T) {
	view := Defaults("")
	if view.Engine != "librespeed" {
		t.Fatalf("public default = %q, want librespeed", view.Engine)
	}
	input := validInput()
	input.Engine = view.Engine
	if err := Validate(input); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ookla", "speedtestcli", "cloudflare"} {
		input.Engine = name
		if err := Validate(input); err == nil {
			t.Errorf("public settings accepted %q", name)
		}
	}
}
