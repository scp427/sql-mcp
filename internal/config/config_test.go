package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseDefaultsAndFields(t *testing.T) {
	cfg, err := Parse([]byte(`
default_datasource: local
datasources:
  - name: local
    driver: sqlite
    dsn: ./data/app.db
  - name: analytics
    driver: postgres
    dsn: postgres://user:pass@localhost:5432/db
    readonly: false
    database: public
    allow_databases: [public, reporting]
    allow_tables: [public.users, orders]
    timeout_seconds: 5
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.DefaultSourceName() != "local" {
		t.Errorf("default = %q", cfg.DefaultSourceName())
	}
	if len(cfg.Datasources) != 2 {
		t.Fatalf("sources = %d", len(cfg.Datasources))
	}
	local := cfg.Datasources[0]
	if !local.ReadOnly {
		t.Error("readonly should default to true")
	}
	if local.Timeout != 30*time.Second {
		t.Errorf("timeout = %v", local.Timeout)
	}
	if local.Driver != "sqlite" {
		t.Errorf("driver = %q", local.Driver)
	}
	an := cfg.Datasources[1]
	if an.Driver != "postgresql" {
		t.Errorf("driver = %q", an.Driver)
	}
	if an.ReadOnly {
		t.Error("readonly: false should be honored")
	}
	if an.Timeout != 5*time.Second {
		t.Errorf("timeout = %v", an.Timeout)
	}
	if len(an.AllowDatabases) != 2 || len(an.AllowTables) != 2 || an.Database != "public" {
		t.Errorf("unexpected allow fields: %+v", an)
	}
}

func TestSingleSourceBecomesDefault(t *testing.T) {
	cfg, err := Parse([]byte(`
datasources:
  - name: only
    driver: mysql
    dsn: user:pass@tcp(localhost:3306)/app
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.DefaultSourceName() != "only" {
		t.Errorf("default = %q", cfg.DefaultSourceName())
	}
}

func TestParseErrors(t *testing.T) {
	cases := map[string]string{
		"empty":                   "",
		"no datasources":          "default_datasource: x\n",
		"unknown field":           "datasources:\n  - name: a\n    driver: sqlite\n    dsn: x\n    read_only: true\n",
		"missing name":            "datasources:\n  - driver: sqlite\n    dsn: x\n",
		"whitespace name":         "datasources:\n  - name: \"a b\"\n    driver: sqlite\n    dsn: x\n",
		"unknown driver":          "datasources:\n  - name: a\n    driver: oracle\n    dsn: x\n",
		"missing dsn":             "datasources:\n  - name: a\n    driver: sqlite\n",
		"duplicate name":          "datasources:\n  - {name: a, driver: sqlite, dsn: x}\n  - {name: a, driver: sqlite, dsn: y}\n",
		"missing default":         "default_datasource: nope\ndatasources:\n  - {name: a, driver: sqlite, dsn: x}\n",
		"negative timeout":        "datasources:\n  - {name: a, driver: sqlite, dsn: x, timeout_seconds: -1}\n",
		"too large timeout":       "datasources:\n  - {name: a, driver: sqlite, dsn: x, timeout_seconds: 3601}\n",
		"multiple yaml documents": "datasources:\n  - {name: a, driver: sqlite, dsn: x}\n---\ndatasources: []\n",
	}
	for name, input := range cases {
		if _, err := Parse([]byte(input)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestParseErrorMentionsSource(t *testing.T) {
	_, err := Parse([]byte("datasources:\n  - name: prod\n    driver: oracle\n    dsn: x\n"))
	if err == nil || !strings.Contains(err.Error(), "prod") {
		t.Fatalf("error should name the datasource: %v", err)
	}
}

func TestExampleConfigIsValid(t *testing.T) {
	cfg, err := LoadFile(filepath.Join("..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatalf("LoadFile(config.example.yaml): %v", err)
	}
	if len(cfg.Datasources) != 3 {
		t.Fatalf("datasources = %d, want 3", len(cfg.Datasources))
	}
	if cfg.DefaultDatasource != "app_sqlite" {
		t.Fatalf("default_datasource = %q", cfg.DefaultDatasource)
	}
	wantDrivers := []string{"sqlite", "mysql", "postgresql"}
	for i, want := range wantDrivers {
		if cfg.Datasources[i].Driver != want {
			t.Fatalf("datasources[%d].Driver = %q, want %q", i, cfg.Datasources[i].Driver, want)
		}
		if !cfg.Datasources[i].ReadOnly {
			t.Fatalf("datasources[%d] should be readonly", i)
		}
	}
}
