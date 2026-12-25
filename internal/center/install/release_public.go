//go:build speedtest_public

package install

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// manifestPin is the lowercase hex SHA-256 of SHA256SUMS, supplied at build time:
// -ldflags "-X <module>/internal/center/install.manifestPin=<digest>"
var manifestPin string

const (
	manifestName    = "SHA256SUMS"
	maxArtifactSize = 256 << 20
)

// servedArtifacts are the exact files SHA256SUMS must cover, in addition to itself.
var servedArtifacts = []string{"speedtest-agent-linux-amd64", "speedtest-agent-linux-arm64", "speedtest-agent.service"}

var errMalformed = errors.New("install: SHA256SUMS malformed")

func isLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// readRegular reads a regular, non-symlink file and verifies it was not swapped between checks.
func readRegular(dir, name string) ([]byte, error) {
	bad := errors.New("install: " + name + " missing or not a regular file")
	path := filepath.Join(dir, name)
	pre, err := os.Lstat(path)
	if err != nil || !pre.Mode().IsRegular() {
		return nil, bad
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, bad
	}
	defer f.Close()
	if post, err := f.Stat(); err != nil || !os.SameFile(pre, post) || !post.Mode().IsRegular() {
		return nil, bad
	}
	b, err := io.ReadAll(io.LimitReader(f, maxArtifactSize+1))
	if err != nil || len(b) > maxArtifactSize {
		return nil, errors.New("install: " + name + " unreadable or too large")
	}
	return b, nil
}

func digestEqual(b []byte, want string) bool {
	sum := sha256.Sum256(b)
	return subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(want)) == 1
}

// loadPublicArtifacts returns verified in-memory payloads so later file replacement has no effect.
const installProfile = "public"

func loadPublicArtifacts(dir string) (map[string][]byte, error) {
	if !isLowerHex64(manifestPin) {
		return nil, errors.New("install: build manifest pin missing or malformed")
	}
	manifest, err := readRegular(dir, manifestName)
	if err != nil {
		return nil, err
	}
	if !digestEqual(manifest, manifestPin) {
		return nil, errors.New("install: SHA256SUMS digest mismatch")
	}
	if len(manifest) == 0 || manifest[len(manifest)-1] != '\n' {
		return nil, errMalformed
	}
	allowed := make(map[string]bool, len(servedArtifacts))
	for _, n := range servedArtifacts {
		allowed[n] = true
	}
	want := make(map[string]string, len(servedArtifacts))
	for _, line := range strings.Split(string(manifest[:len(manifest)-1]), "\n") {
		if len(line) < 67 || line[64:66] != "  " || !isLowerHex64(line[:64]) {
			return nil, errMalformed
		}
		name := line[66:]
		if !allowed[name] {
			return nil, errors.New("install: SHA256SUMS lists unexpected artifact")
		}
		if _, dup := want[name]; dup {
			return nil, errors.New("install: SHA256SUMS duplicate entry for " + name)
		}
		want[name] = line[:64]
	}
	out := make(map[string][]byte, len(servedArtifacts)+1)
	for _, name := range servedArtifacts {
		sum, ok := want[name]
		if !ok {
			return nil, errors.New("install: SHA256SUMS missing entry for " + name)
		}
		b, err := readRegular(dir, name)
		if err != nil {
			return nil, err
		}
		if !digestEqual(b, sum) {
			return nil, errors.New("install: digest mismatch for " + name)
		}
		out[name] = b
	}
	out[manifestName] = manifest
	return out, nil
}
