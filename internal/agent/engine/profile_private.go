//go:build !speedtest_public

package engine

import (
	"fmt"

	"github.com/jooservices/speedtest/internal/shared/enginecap"
)

// DefaultName is the implicit engine in the private profile.
const DefaultName = enginecap.DefaultFleet

// AllowServerFallback permits retrying an unavailable pin with automatic selection.
const AllowServerFallback = true

func profileAllowsLocal(name string) bool { return enginecap.Local(name) }

func newOtherEngine(name string) (Engine, error) {
	switch name {
	case "ookla":
		c, err := ConfigFromEnv()
		if err != nil {
			return nil, err
		}
		return NewOokla(c)
	case "speedtestcli":
		c, err := SpeedtestCLIConfigFromEnv()
		if err != nil {
			return nil, err
		}
		return NewSpeedtestCLI(c)
	default:
		return nil, fmt.Errorf("unsupported speed test engine %q", name)
	}
}

func privateManagedBinary(runner Engine) string {
	if e, ok := runner.(*Ookla); ok {
		return e.config.Binary
	}
	return ""
}

func loadProfileServers(LibreSpeedConfig) (localLibreServers, error) {
	return localLibreServers{}, nil
}

// ValidateLocalServers always fails in the private profile: it has no local server list, so a
// successful validation must never be reported.
func ValidateLocalServers(string) error {
	return fmt.Errorf("this build does not use a local server list")
}
