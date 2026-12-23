//go:build speedtest_public

package engine

import (
	"fmt"
	"os"
)

// DefaultName is empty so the operator must select LibreSpeed explicitly.
const DefaultName = ""

// AllowServerFallback is false so a failed pin never triggers automatic selection.
const AllowServerFallback = false

func profileAllowsLocal(name string) bool { return name == "librespeed" }

func newOtherEngine(name string) (Engine, error) {
	return nil, fmt.Errorf("public agent requires the librespeed engine, got %q", name)
}

func privateManagedBinary(Engine) string { return "" }

func loadProfileServers(c LibreSpeedConfig) (localLibreServers, error) {
	if c.ServerJSON != "" {
		return localLibreServers{}, fmt.Errorf("public agent requires a local LibreSpeed server list")
	}
	return loadPublicLibreServers(os.Getenv("SPEEDTEST_LIBRESPEED_LOCAL_JSON"))
}
