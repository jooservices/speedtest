// Package enginecap defines the engine identities supported across the agent
// and center. Adding a fleet member also requires storage and adapter support.
package enginecap

import "slices"

// FleetNames returns the capabilities common to scheduling, ingestion and history.
func FleetNames() []string { return []string{"ookla", "librespeed"} }

// Fleet reports whether a name is supported end to end, before host discovery.
func Fleet(name string) bool { return slices.Contains(FleetNames(), name) }

// Local also allows the standalone Python adapter.
func Local(name string) bool { return Fleet(name) || name == "speedtestcli" }
