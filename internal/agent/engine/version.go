package engine

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	// defaultVersionProbeTimeout bounds one local --version process.
	defaultVersionProbeTimeout = 5 * time.Second
	// versionHoldBound is the most a finished run waits for an in-flight banner probe.
	// It never extends past the measurement/caller context deadline.
	versionHoldBound = 50 * time.Millisecond
)

const (
	maxVersionOutput = 512
	versionBanner    = "Speedtest by Ookla "
	maxBuildHex      = 40
)

// versionState caches the trusted local version for one observed executable identity.
type versionState struct {
	mu      sync.Mutex
	timeout time.Duration
	hold    time.Duration
	file    fs.FileInfo    // the most recently observed identity
	version string         // empty means unidentified
	flight  *versionFlight // shared by callers observing the same executable state
}

func newVersionState() *versionState {
	return &versionState{timeout: defaultVersionProbeTimeout, hold: versionHoldBound}
}

// versionFlight owns the probe descriptor. Its value is published by closing done.
type versionFlight struct {
	executable *os.File
	identity   fs.FileInfo
	done       chan struct{}
	version    string
}

// versionProbe carries an immediate cache hit or a handle to a bounded background probe.
type versionProbe struct {
	version string
	flight  *versionFlight
	hold    time.Duration
}

func (p versionProbe) wait(ctx context.Context) string {
	if ctx.Err() != nil {
		return ""
	}
	if p.flight == nil {
		return p.version
	}
	t := time.NewTimer(p.hold)
	defer t.Stop()
	select {
	case <-p.flight.done:
		return p.flight.version
	case <-t.C:
	case <-ctx.Done():
	}
	return ""
}

func sameFileState(a, b fs.FileInfo) bool {
	// An in-place replacement can preserve length and mtime, but changes ctime.
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime()) && sameChangeTime(a, b)
}

func unchangedExecutable(file *os.File, expected fs.FileInfo) bool {
	info, err := file.Stat()
	return err == nil && sameFileState(expected, info)
}

func (v *versionState) lookup(file *os.File, identity fs.FileInfo) versionProbe {
	if v == nil {
		return versionProbe{}
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.file != nil && sameFileState(identity, v.file) {
		return versionProbe{version: v.version}
	}
	if f := v.flight; f != nil && sameFileState(identity, f.identity) {
		return versionProbe{flight: f, hold: v.hold}
	}
	executable, err := duplicateExecutable(file)
	if err != nil {
		return versionProbe{}
	}
	f := &versionFlight{executable: executable, identity: identity, done: make(chan struct{})}
	v.flight = f
	go v.runFlight(f)
	return versionProbe{flight: f, hold: v.hold}
}

func (v *versionState) runFlight(f *versionFlight) {
	defer func() { _ = f.executable.Close() }()
	version := runVersionProbe(f.executable, v.timeout)
	unchanged := unchangedExecutable(f.executable, f.identity)
	if unchanged {
		f.version = version
	}
	v.mu.Lock()
	if v.flight == f {
		v.flight = nil
		if unchanged {
			v.file, v.version = f.identity, version
		}
	}
	v.mu.Unlock()
	close(f.done)
}

func runVersionProbe(executable *os.File, timeout time.Duration) string {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := versionCommand(ctx, executable)
	cmd.WaitDelay = 100 * time.Millisecond
	stdout, stderr := capture{limit: maxVersionOutput}, capture{limit: maxVersionOutput}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil || ctx.Err() != nil || stdout.overflow {
		return ""
	}
	return parseVersionBanner(stdout.data)
}

// parseVersionBanner keeps only the numeric version token of a strict
// "Speedtest by Ookla A.B.C.D (hexbuild) ..." first line; the rest is discarded.
func parseVersionBanner(out []byte) string {
	if i := bytes.IndexByte(out, '\n'); i >= 0 {
		out = out[:i]
	}
	line := string(out)
	if !strings.HasPrefix(line, versionBanner) {
		return ""
	}
	fields := strings.Fields(line[len(versionBanner):])
	if len(fields) < 2 || !validLocalVersion(fields[0]) || !validBuild(fields[1]) {
		return ""
	}
	return fields[0]
}

// validLocalVersion requires the exact four-component form. It may be IPv4-shaped,
// which is acceptable only because the banner and build were validated locally.
func validLocalVersion(v string) bool {
	return validDotted(v) && strings.Count(v, ".") == 3
}

func validBuild(s string) bool {
	if len(s) < 3 || len(s) > maxBuildHex+2 || s[0] != '(' || s[len(s)-1] != ')' {
		return false
	}
	return strings.Trim(s[1:len(s)-1], "0123456789abcdefABCDEF") == ""
}
