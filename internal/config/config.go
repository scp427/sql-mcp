// Package config loads the datasource configuration that is intentionally kept
// outside the MCP tool surface.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"
)

const (
	defaultTimeoutSeconds = 30
	maxTimeoutSeconds     = 3600
)

// Config is the validated, defaulted runtime configuration.
type Config struct {
	DefaultDatasource string
	Datasources       []Source
}

// Source is one validated datasource definition.
type Source struct {
	Name           string
	Driver         string // mysql, postgresql or sqlite
	DSN            string
	ReadOnly       bool
	Database       string
	AllowDatabases []string
	AllowTables    []string
	Timeout        time.Duration
}

type rawConfig struct {
	DefaultDatasource string          `yaml:"default_datasource"`
	Datasources       []rawDatasource `yaml:"datasources"`
}

type rawDatasource struct {
	Name           string   `yaml:"name"`
	Driver         string   `yaml:"driver"`
	DSN            string   `yaml:"dsn"`
	ReadOnly       *bool    `yaml:"readonly"`
	Database       string   `yaml:"database"`
	AllowDatabases []string `yaml:"allow_databases"`
	AllowTables    []string `yaml:"allow_tables"`
	TimeoutSeconds int      `yaml:"timeout_seconds"`
}

// LoadFile reads and validates a YAML configuration file.
func LoadFile(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return cfg, nil
}

// Parse parses YAML with strict field checking, applies defaults and validates
// the configuration.
func Parse(data []byte) (*Config, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var raw rawConfig
	if err := dec.Decode(&raw); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("configuration is empty")
		}
		return nil, fmt.Errorf("parse YAML: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err == nil {
		return nil, fmt.Errorf("multiple YAML documents are not supported")
	} else if !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse YAML: %w", err)
	}

	return validate(raw)
}

func validate(raw rawConfig) (*Config, error) {
	if len(raw.Datasources) == 0 {
		return nil, fmt.Errorf("datasources must contain at least one entry")
	}
	cfg := &Config{
		DefaultDatasource: strings.TrimSpace(raw.DefaultDatasource),
	}
	seen := make(map[string]struct{}, len(raw.Datasources))
	for idx, rd := range raw.Datasources {
		src, err := validateSource(idx, rd)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[src.Name]; dup {
			return nil, fmt.Errorf("datasource name %q is duplicated", src.Name)
		}
		seen[src.Name] = struct{}{}
		cfg.Datasources = append(cfg.Datasources, src)
	}
	if cfg.DefaultDatasource != "" {
		if _, ok := seen[cfg.DefaultDatasource]; !ok {
			return nil, fmt.Errorf("default_datasource %q is not defined in datasources", cfg.DefaultDatasource)
		}
	}
	return cfg, nil
}

func validateSource(idx int, rd rawDatasource) (Source, error) {
	label := fmt.Sprintf("datasources[%d]", idx)
	name := strings.TrimSpace(rd.Name)
	if name == "" {
		return Source{}, fmt.Errorf("%s: name is required", label)
	}
	for _, r := range name {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return Source{}, fmt.Errorf("%s: name %q must not contain whitespace or control characters", label, name)
		}
	}
	label = fmt.Sprintf("datasource %q", name)

	driver, err := normalizeDriver(rd.Driver)
	if err != nil {
		return Source{}, fmt.Errorf("%s: %w", label, err)
	}
	if strings.TrimSpace(rd.DSN) == "" {
		return Source{}, fmt.Errorf("%s: dsn is required", label)
	}

	readOnly := true
	if rd.ReadOnly != nil {
		readOnly = *rd.ReadOnly
	}

	timeout := defaultTimeoutSeconds
	if rd.TimeoutSeconds < 0 {
		return Source{}, fmt.Errorf("%s: timeout_seconds must not be negative", label)
	}
	if rd.TimeoutSeconds > maxTimeoutSeconds {
		return Source{}, fmt.Errorf("%s: timeout_seconds must not exceed %d", label, maxTimeoutSeconds)
	}
	if rd.TimeoutSeconds > 0 {
		timeout = rd.TimeoutSeconds
	}

	return Source{
		Name:           name,
		Driver:         driver,
		DSN:            rd.DSN,
		ReadOnly:       readOnly,
		Database:       strings.TrimSpace(rd.Database),
		AllowDatabases: rd.AllowDatabases,
		AllowTables:    rd.AllowTables,
		Timeout:        time.Duration(timeout) * time.Second,
	}, nil
}

func normalizeDriver(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "mysql":
		return "mysql", nil
	case "postgresql", "postgres":
		return "postgresql", nil
	case "sqlite":
		return "sqlite", nil
	default:
		return "", fmt.Errorf("unsupported driver %q (want mysql, postgresql or sqlite)", raw)
	}
}

// SourceNames returns datasource aliases in configuration order.
func (c *Config) SourceNames() []string {
	names := make([]string, 0, len(c.Datasources))
	for _, s := range c.Datasources {
		names = append(names, s.Name)
	}
	return names
}

// DefaultSourceName returns the configured default, or the only source when
// exactly one is configured.
func (c *Config) DefaultSourceName() string {
	if c.DefaultDatasource != "" {
		return c.DefaultDatasource
	}
	if len(c.Datasources) == 1 {
		return c.Datasources[0].Name
	}
	return ""
}
