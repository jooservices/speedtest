// Package slotevidence defines the wire values an agent reports for opted-in
// scheduled measurements: the slot a result belongs to, minutes it
// deliberately skipped, and a heartbeat acknowledging the applied config
// revision.
//
// The types validate only their own fields. Decoding and cross-record checks
// such as revision currency, overlap and ownership belong to the center.
package slotevidence

import (
	"strconv"
	"strings"

	"github.com/jooservices/speedtest/internal/shared/enginecap"
)

// MaxSkips bounds the number of skips carried by one heartbeat.
const MaxSkips = 32

// maxMinute is the last UTC minute of year 9999, in Unix minutes.
const maxMinute = 253402300800/60 - 1

// Slot identifies the scheduled UTC minute a measurement was taken for, under
// the config revision that scheduled it.
type Slot struct {
	Revision string `json:"revision"`
	Minute   int64  `json:"minute"`
}

// Skip reports an inclusive range of scheduled UTC minutes on one engine that
// were not measured, for example during provider backoff or after a slot
// expired before it could run.
type Skip struct {
	Engine   string `json:"engine"`
	Revision string `json:"revision"`
	From     int64  `json:"from"`
	Through  int64  `json:"through"`
}

// Heartbeat acknowledges the config revision the agent has applied. Skips may
// refer to earlier revisions.
type Heartbeat struct {
	Revision string `json:"revision"`
	Skips    []Skip `json:"skips,omitempty"`
}

// Valid reports whether s has a canonical revision and an in-range minute.
func (s Slot) Valid() bool {
	return validRevision(s.Revision) && validMinute(s.Minute)
}

// Valid reports whether s names a fleet engine, has a canonical revision and
// covers a non-empty in-range span of minutes.
func (s Skip) Valid() bool {
	return enginecap.Fleet(s.Engine) && validRevision(s.Revision) &&
		validMinute(s.From) && validMinute(s.Through) && s.Through >= s.From
}

// Valid reports whether h has a canonical revision and at most MaxSkips skips,
// each of which is valid.
func (h Heartbeat) Valid() bool {
	if !validRevision(h.Revision) || len(h.Skips) > MaxSkips {
		return false
	}
	for _, s := range h.Skips {
		if !s.Valid() {
			return false
		}
	}
	return true
}

// validRevision accepts the center's "config.schedule" form: two canonical
// nonnegative int64 decimals joined by a single dot.
func validRevision(r string) bool {
	config, schedule, ok := strings.Cut(r, ".")
	return ok && canonicalInt64(config) && canonicalInt64(schedule)
}

// canonicalInt64 accepts ASCII digits without sign, whitespace or leading
// zeros (except "0") that fit in an int64.
func canonicalInt64(s string) bool {
	if s == "" || (len(s) > 1 && s[0] == '0') {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	_, err := strconv.ParseInt(s, 10, 64)
	return err == nil
}

func validMinute(m int64) bool { return m > 0 && m <= maxMinute }
