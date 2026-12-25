//go:build !speedtest_public

package enginecap

// PublicProfile selects the public distribution's provisioned engines.
const PublicProfile = false

// DefaultFleet is the initial engine given to a new node.
const DefaultFleet = "ookla"
