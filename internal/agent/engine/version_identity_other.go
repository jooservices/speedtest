//go:build !linux && !darwin

package engine

import "io/fs"

// Without reliable change times, a local version cannot be tied to the measurement.
func sameChangeTime(a, b fs.FileInfo) bool { return false }
