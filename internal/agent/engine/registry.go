package engine

import (
	"errors"

	"github.com/jooservices/speedtest/internal/shared/enginecap"
)

// NewConfigured selects a configured engine for one node. Zero leaves the
// LibreSpeed concurrency at its environment default.
func NewConfigured(name string, parallelConnections int) (Engine, error) {
	if parallelConnections < 0 {
		return nil, errors.New("parallel_connections must be positive")
	}
	if name == "" {
		name = DefaultName
	}
	if name != "librespeed" {
		return newOtherEngine(name)
	}
	c, err := LibreSpeedConfigFromEnv()
	if err != nil {
		return nil, err
	}
	if parallelConnections > 0 {
		c.Concurrent = parallelConnections
	}
	return NewLibreSpeed(c)
}

// SupportsLocal reports whether a config may select the engine.
func SupportsLocal(name string) bool {
	return profileAllowsLocal(name)
}

// SupportsManaged reports whether the profile can schedule and discover the engine.
func SupportsManaged(name string) bool {
	return enginecap.Fleet(name) && SupportsLocal(name)
}
