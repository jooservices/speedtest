// Package release reads the published manifest shared by owner views and agent configuration.
package release

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jooservices/speedtest/internal/shared/agentid"
)

var versionPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-([0-9A-Za-z-]+\.)*[0-9A-Za-z-]+)?(\+([0-9A-Za-z-]+\.)*[0-9A-Za-z-]+)?$`)
var hashPattern = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

// The artifacts the center serves to a node, named once: the manifest may list more, and the deployment
// deliberately ships only these (deploy/prod/prod.sh), so only these have to exist on disk.
const servedArtifacts = `speedtest-agent-linux-(amd64|arm64)|speedtest-agent\.service`

var servedPattern = regexp.MustCompile(`^(` + servedArtifacts + `)$`)
var filePattern = regexp.MustCompile(`^(` + servedArtifacts + `|speedtest-(center|migrate)-linux-amd64)$`)

type manifest struct {
	Version string            `json:"version"`
	Commit  string            `json:"commit"`
	BuiltAt time.Time         `json:"builtAt"`
	Files   map[string]string `json:"files"`
}

// Catalog keeps the last valid manifest and attempts at most one read per minute.
// It is safe to share between all HTTP handlers.
type Catalog struct {
	Dir, PublicURL string
	Logger         *slog.Logger
	mu             sync.Mutex
	checked        time.Time
	failedSince    time.Time
	cached         *manifest
	now            func() time.Time
	warned         missingIncident
	warnedAt       time.Time
}

func validVersion(v string) bool {
	if len(v) > 64 || !versionPattern.MatchString(v) {
		return false
	}
	base := strings.SplitN(v, "+", 2)[0]
	if _, pre, ok := strings.Cut(base, "-"); ok {
		for _, part := range strings.Split(pre, ".") {
			if len(part) > 1 && part[0] == '0' && strings.Trim(part, "0123456789") == "" {
				return false
			}
		}
	}
	return true
}

// Keep the parsed release version for diagnostics without returning a partial manifest.
type artifactError struct {
	error
	version string
}

type missingArtifactError string

func (name missingArtifactError) Error() string {
	return string(name)
}

type missingIncident struct{ version, name string }

func load(dir string) (*manifest, error) {
	data, err := os.ReadFile(filepath.Join(dir, "release.json"))
	if err != nil {
		return nil, err
	}
	var m manifest
	if json.Unmarshal(data, &m) != nil || !validVersion(m.Version) || m.Commit == "" || m.BuiltAt.IsZero() || len(m.Files) == 0 {
		return nil, errors.New("invalid release metadata")
	}
	if err = validateFiles(dir, m.Files); err != nil {
		return nil, &artifactError{error: err, version: m.Version}
	}
	return &m, nil
}

// validateFiles checks every manifest entry. The center serves only the agent
// binaries and unit, so only those must be regular files. Center and migrator
// binaries stay in the release record and are not required on disk.
func validateFiles(dir string, files map[string]string) error {
	served := false
	missing := ""
	for name, hash := range files {
		if !filePattern.MatchString(name) || !hashPattern.MatchString(hash) {
			return errors.New("invalid release artifact")
		}
		if !servedPattern.MatchString(name) {
			continue
		}
		served = true
		info, err := os.Lstat(filepath.Join(dir, name))
		if (err != nil || !info.Mode().IsRegular()) && (missing == "" || name < missing) {
			missing = name
		}
	}
	if missing != "" {
		// The operator has to know which file to publish, so the warning this error becomes names it.
		return fmt.Errorf("missing release artifact %w", missingArtifactError(missing))
	}
	if !served {
		return errors.New("missing release artifact: the manifest lists none that the center serves")
	}
	return nil
}

// refresh runs under mu for the entire read and replacement. Only a successful
// read replaces the manifest. Failed reads still start the one-minute refresh interval.
func (c *Catalog) refresh(now time.Time) {
	if !c.checked.IsZero() && now.Sub(c.checked) < time.Minute {
		return
	}
	c.checked = now
	next, err := load(c.Dir)
	if err == nil {
		c.cached = next
		c.failedSince = time.Time{}
		c.warned = missingIncident{}
		return
	}
	if c.failedSince.IsZero() {
		c.failedSince = now
	}
	logger := c.Logger
	if logger == nil {
		logger = slog.Default()
	}
	var artifact *artifactError
	if errors.As(err, &artifact) {
		logger = logger.With("manifest_version", artifact.version)
	}
	var missing missingArtifactError
	// Only a named missing artifact can replace the last missing-artifact warning.
	if artifact != nil && errors.As(artifact.error, &missing) {
		incident := missingIncident{version: artifact.version, name: string(missing)}
		if incident == c.warned && now.Sub(c.warnedAt) < 5*time.Minute {
			return
		}
		c.warned, c.warnedAt = incident, now
	}
	logger.Warn("agent release manifest unavailable", "error", err,
		"unreadable_seconds", int64(now.Sub(c.failedSince)/time.Second))
}

// Advertisement returns the release for this node's platform, or nil when unavailable.
// After a failed refresh it keeps returning the verified last-good release, so
// node configuration stays stable while the publication is repaired.
func (c *Catalog) Advertisement(agent string) map[string]any {
	return c.advertise(agent, false)
}

// CurrentAdvertisement is Advertisement limited to a manifest confirmed by the
// latest refresh. A retained last-good release is withheld so announcements
// (heartbeat release events) never fire from stale availability. The refresh
// and the failure check happen under the same lock, as one catalog read.
func (c *Catalog) CurrentAdvertisement(agent string) map[string]any {
	return c.advertise(agent, true)
}

func (c *Catalog) advertise(agent string, currentOnly bool) map[string]any {
	if c == nil || c.Dir == "" || c.PublicURL == "" {
		return nil
	}
	now := time.Now()
	if c.now != nil {
		now = c.now()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refresh(now)
	if c.cached == nil || (currentOnly && !c.failedSince.IsZero()) {
		return nil
	}
	_, platform := agentid.Parse(agent)
	name := "speedtest-agent-" + platform
	hash, ok := c.cached.Files[name]
	if !ok {
		return nil
	}
	advertised := map[string]any{"version": c.cached.Version, "url": strings.TrimRight(c.PublicURL, "/") + "/download/" + name, "sha256": strings.ToLower(hash)}
	// The existing updater accepts any different version. Only advertise upgrades,
	// so automatic updates cannot downgrade a node or replace a development build.
	if UpdateVersion(agent, advertised) == nil {
		return nil
	}
	return advertised
}

// UpdateVersion only offers stable nodes a strictly newer SemVer release.
// Build metadata has no precedence; development and prerelease nodes are ignored.
func UpdateVersion(agent string, advertisement map[string]any) any {
	display, _ := agentid.Parse(agent)
	current := strings.TrimPrefix(display, "speedtest-agent/")
	target, _ := advertisement["version"].(string)
	if !validVersion(current) || !validVersion(target) || strings.Contains(strings.SplitN(current, "+", 2)[0], "-") {
		return nil
	}
	a := strings.Split(strings.SplitN(current, "+", 2)[0], ".")
	b := strings.Split(strings.SplitN(strings.SplitN(target, "+", 2)[0], "-", 2)[0], ".")
	for i := range a {
		if a[i] == b[i] {
			continue
		}
		if len(a[i]) < len(b[i]) || len(a[i]) == len(b[i]) && a[i] < b[i] {
			return target
		}
		return nil
	}
	return nil
}
