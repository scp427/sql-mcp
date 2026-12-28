// Package redact removes datasource configuration values from error messages
// before they are returned to an MCP client.
package redact

import (
	"net"
	"sort"
	"strconv"
	"strings"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
)

// Redactor replaces known secret substrings with "<redacted>".
type Redactor struct {
	secrets []string
}

// Build collects configuration values that must never reach an MCP client.
// DSN parsing is best-effort here; datasource validation reports parse errors
// separately.
func Build(driver, dsn, database string) *Redactor {
	seen := make(map[string]struct{})
	var secrets []string
	add := func(v string) {
		if v == "" {
			return
		}
		if _, ok := seen[v]; ok {
			return
		}
		seen[v] = struct{}{}
		secrets = append(secrets, v)
	}
	add(dsn)
	add(strings.TrimSpace(database))

	switch driver {
	case "mysql":
		if cfg, err := mysql.ParseDSN(dsn); err == nil {
			add(cfg.User)
			add(cfg.Passwd)
			add(cfg.Addr)
			if host, _, splitErr := net.SplitHostPort(cfg.Addr); splitErr == nil {
				add(host)
			}
			add(cfg.DBName)
		}
	case "postgresql":
		if cfg, err := pgx.ParseConfig(dsn); err == nil {
			add(cfg.Host)
			add(strconv.Itoa(int(cfg.Port)))
			add(cfg.User)
			add(cfg.Password)
			add(cfg.Database)
		}
	case "sqlite":
		p := dsn
		p = strings.TrimPrefix(p, "file:")
		if idx := strings.IndexByte(p, '?'); idx >= 0 {
			p = p[:idx]
		}
		p = strings.TrimPrefix(p, "//")
		if p != ":memory:" && strings.TrimSpace(p) != "" {
			add(p)
		}
	}

	sort.Slice(secrets, func(i, j int) bool {
		if len(secrets[i]) != len(secrets[j]) {
			return len(secrets[i]) > len(secrets[j])
		}
		return secrets[i] < secrets[j]
	})
	return &Redactor{secrets: secrets}
}

// String returns s with every known configuration value replaced.
func (r *Redactor) String(s string) string {
	for _, secret := range r.secrets {
		s = strings.ReplaceAll(s, secret, "<redacted>")
	}
	return s
}
