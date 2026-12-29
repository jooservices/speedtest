package engine

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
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

// versionState caches the trusted local version for one executable identity.
// It is never populated from measurement output.
type versionState struct {
	mu      sync.Mutex
	timeout time.Duration // per-instance bound for one probe process
	hold    time.Duration // per-instance bound for waiting after a measurement
	path    string
	fi      fs.FileInfo
	probed  bool
	version string         // empty means unidentified
	flight  *versionFlight // at most one in-flight probe per executable identity
}

func newVersionState() *versionState {
	return &versionState{timeout: defaultVersionProbeTimeout, hold: versionHoldBound}
}

// versionFlight is one background probe. value and ok are written before done is closed.
type versionFlight struct {
	path  string
	fi    fs.FileInfo
	done  chan struct{}
	value string
}

func (f *versionFlight) result() executableVersion {
	return executableVersion{f.path, f.fi, f.value}
}

// versionProbe is either an already cached answer or a handle on an in-flight probe.
type versionProbe struct {
	ready  executableVersion
	flight *versionFlight
	hold   time.Duration
}

// wait returns the probe outcome without blocking beyond hold, and not at all once ctx is done.
func (p versionProbe) wait(ctx context.Context) executableVersion {
	if ctx.Err() != nil {
		return executableVersion{}
	}
	f := p.flight
	if f == nil {
		return p.ready
	}
	select {
	case <-f.done:
		return f.result()
	default:
	}
	t := time.NewTimer(p.hold)
	defer t.Stop()
	select {
	case <-f.done:
		return f.result()
	case <-t.C:
	case <-ctx.Done():
	}
	return executableVersion{}
}

func sameFileState(a, b fs.FileInfo) bool {
	// An in-place replacement can preserve length and mtime, but changes ctime.
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime()) && sameChangeTime(a, b)
}

type executableVersion struct {
	path  string
	file  fs.FileInfo
	value string
}

// verifiedValue rechecks the identity after running the measurement. A binary
// replaced during the run has no reliable local provenance for that result.
func (v executableVersion) verifiedValue() string {
	if v.value == "" {
		return ""
	}
	after, err := os.Stat(v.path)
	if err != nil || !sameFileState(v.file, after) {
		return ""
	}
	return v.value
}

// startVersionProbe never blocks on the probe. A cached identity answers immediately; a
// new or replaced identity starts one background "--version" process, shared by concurrent
// runs, whose outcome (including an unidentified one) is then cached. The shared probe has
// its own deadline. Each caller can stop waiting independently. The version command receives
// only --version.
func (e *Ookla) startVersionProbe(ctx context.Context, cmd *exec.Cmd) versionProbe {
	if e.ver == nil || cmd.Err != nil || ctx.Err() != nil {
		return versionProbe{}
	}
	path, err := resolvedExecutablePath(cmd.Path)
	if err != nil {
		return versionProbe{}
	}
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() || !sameChangeTime(fi, fi) {
		return versionProbe{}
	}
	// Both commands must use this target even if the configured alias is retargeted.
	cmd.Path = path
	return e.ver.lookup(path, fi)
}

func resolvedExecutablePath(path string) (string, error) {
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	// An absolute path also prevents the probe from performing a second PATH lookup.
	return filepath.Abs(target)
}

func (v *versionState) lookup(path string, fi fs.FileInfo) versionProbe {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.probed && v.path == path && sameFileState(fi, v.fi) {
		return versionProbe{ready: executableVersion{path, fi, v.version}}
	}
	f := v.flight
	if f == nil || f.path != path || !sameFileState(fi, f.fi) {
		f = &versionFlight{path: path, fi: fi, done: make(chan struct{})}
		v.flight = f
		go v.runFlight(f)
	}
	return versionProbe{flight: f, hold: v.hold}
}

func (v *versionState) runFlight(f *versionFlight) {
	value := runVersionProbe(context.Background(), f.path, v.timeout)
	after, err := os.Stat(f.path)
	unchanged := err == nil && sameFileState(f.fi, after)
	if unchanged {
		f.value = value
	}
	v.mu.Lock()
	if v.flight == f {
		v.flight = nil
		if unchanged {
			v.path, v.fi, v.probed, v.version = f.path, f.fi, true, value
		} else {
			v.probed = false
		}
	}
	v.mu.Unlock()
	close(f.done)
}

func runVersionProbe(ctx context.Context, path string, timeout time.Duration) string {
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(pctx, path, "--version")
	cmd.WaitDelay = 100 * time.Millisecond
	stdout, stderr := capture{limit: maxVersionOutput}, capture{limit: maxVersionOutput}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil || pctx.Err() != nil || stdout.overflow {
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
