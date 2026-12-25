// Package config loads a node's own configuration from a YAML file. A node
// knows only its own configuration (name, expected speeds and interval) and
// never what it is attached to. Invalid values fail fast with a clear message.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/jooservices/speedtest/internal/agent/engine"
	"github.com/jooservices/speedtest/internal/agent/netpath"
	"gopkg.in/yaml.v3"
)

// DefaultPath is where the node looks for its configuration file when
// SPEEDTEST_AGENT_CONFIG is not set.
const DefaultPath = "/etc/speedtest-agent/config.yaml"

// Config is everything a single node needs to run.
type Config struct {
	// Engine selects the measurement CLI used by this node.
	Engine   string
	ServerID int64
	// Name is the human-readable node name shown in the command center.
	Name string
	// ExpectedDownloadMbps and ExpectedUploadMbps are the speeds the node is
	// compared against, in megabits per second.
	ExpectedDownloadMbps int
	ExpectedUploadMbps   int
	// Interval is how often the node runs a speed test.
	Interval time.Duration
	// ParallelConnections overrides the LibreSpeed CLI concurrency setting.
	// Zero keeps the engine's .env default.
	ParallelConnections int
	// NetworkInterface selects a local network interface for tests. It is
	// mutually exclusive with SourceIP; empty values use the default route.
	NetworkInterface string
	// SourceIP selects a local source address for tests. It is mutually
	// exclusive with NetworkInterface; empty values use the default route.
	SourceIP string
}

// fileConfig is the YAML shape. Pointer fields tell a missing key apart from
// an explicit zero value, so a file can override only some of the defaults.
type fileConfig struct {
	ServerID             *int64  `yaml:"server_id"`
	Engine               *string `yaml:"engine"`
	Name                 *string `yaml:"name"`
	ExpectedDownloadMbps *int    `yaml:"expected_download_mbps"`
	ExpectedUploadMbps   *int    `yaml:"expected_upload_mbps"`
	Interval             *string `yaml:"interval"`
	ParallelConnections  *int    `yaml:"parallel_connections"`
	NetworkInterface     *string `yaml:"network_interface"`
	SourceIP             *string `yaml:"source_ip"`
}

// Load reads the configuration file at path. A missing file is allowed and
// yields the documented defaults; a malformed file or invalid value is an
// error.
func Load(path string) (Config, error) {
	cfg := Config{
		Engine:               engine.DefaultName,
		Name:                 "node",
		ExpectedDownloadMbps: 0,
		ExpectedUploadMbps:   0,
		Interval:             60 * time.Minute,
	}

	if err := applyFile(path, &cfg); err != nil {
		return Config{}, err
	}
	if err := cfg.validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// applyFile overlays the YAML file onto cfg. A missing file is ignored; any
// other read error or a parse error is returned.
func applyFile(path string, cfg *Config) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read config %s: %w", path, err)
	}

	var f fileConfig
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("parse config %s: %w", path, err)
	}

	if f.ServerID != nil {
		cfg.ServerID = *f.ServerID
	}
	if f.Name != nil {
		cfg.Name = strings.TrimSpace(*f.Name)
	}
	if f.Engine != nil {
		cfg.Engine = strings.TrimSpace(*f.Engine)
	}
	if f.ExpectedDownloadMbps != nil {
		cfg.ExpectedDownloadMbps = *f.ExpectedDownloadMbps
	}
	if f.ExpectedUploadMbps != nil {
		cfg.ExpectedUploadMbps = *f.ExpectedUploadMbps
	}
	if f.Interval != nil {
		d, err := parseDuration("interval", *f.Interval)
		if err != nil {
			return err
		}
		cfg.Interval = d
	}
	if f.ParallelConnections != nil {
		cfg.ParallelConnections = *f.ParallelConnections
	}
	if f.NetworkInterface != nil {
		cfg.NetworkInterface = strings.TrimSpace(*f.NetworkInterface)
	}
	if f.SourceIP != nil {
		cfg.SourceIP = strings.TrimSpace(*f.SourceIP)
	}
	return nil
}

func (c Config) validate() error {
	if !engine.SupportsLocal(c.Engine) {
		if engine.DefaultName == "" {
			return fmt.Errorf("public agent requires the librespeed engine, got %q", c.Engine)
		}
		return fmt.Errorf("engine must be ookla, librespeed or speedtestcli, got %q", c.Engine)
	}
	if c.ServerID < 0 {
		return errors.New("server_id must be nonnegative")
	}
	if c.Name == "" {
		return errors.New("name must not be blank")
	}
	if c.ExpectedDownloadMbps < 0 {
		return fmt.Errorf("expected_download_mbps must be >= 0, got %d", c.ExpectedDownloadMbps)
	}
	if c.ExpectedUploadMbps < 0 {
		return fmt.Errorf("expected_upload_mbps must be >= 0, got %d", c.ExpectedUploadMbps)
	}
	if c.Interval <= 0 {
		return fmt.Errorf("interval must be greater than 0, got %s", c.Interval)
	}
	if c.ParallelConnections < 0 || c.ParallelConnections > 64 {
		return fmt.Errorf("parallel_connections must be greater than 0 when set, got %d", c.ParallelConnections)
	}
	if err := (netpath.Binding{Interface: c.NetworkInterface, SourceIP: c.SourceIP}).Validate(); err != nil {
		return fmt.Errorf("network binding: %w", err)
	}
	return nil
}

// NewEngine constructs the measurement engine selected by this node's config.
func (c Config) NewEngine() (engine.Engine, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	return engine.NewConfigured(c.Engine, c.ParallelConnections)
}

// lookup returns the non-empty value of key, reporting whether it was set.
func parseDuration(key, v string) (time.Duration, error) {
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s must be a duration, got %q: %w", key, v, err)
	}
	return d, nil
}
