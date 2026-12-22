package enginecap

import "testing"

func TestAC1CapabilityMatrix(t *testing.T) {
	for _, row := range []struct {
		name         string
		local, fleet bool
	}{
		{"ookla", true, true}, {"librespeed", true, true}, {"speedtestcli", true, false}, {"cloudflare", false, false}, {"", false, false},
	} {
		if Local(row.name) != row.local || Fleet(row.name) != row.fleet {
			t.Errorf("unexpected engine capabilities for %q", row.name)
		}
	}
}
