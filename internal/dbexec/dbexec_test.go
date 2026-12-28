package dbexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"sql-mcp/internal/config"
	"sql-mcp/internal/sqlguard"
)

func seedSQLite(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open seed db: %v", err)
	}
	defer db.Close()
	stmts := []string{
		`CREATE TABLE allowed (id INTEGER PRIMARY KEY, name TEXT, payload BLOB)`,
		`CREATE TABLE secret (id INTEGER PRIMARY KEY, name TEXT)`,
		`INSERT INTO allowed (id, name, payload) VALUES (1, 'alpha', X'62696E')`,
		`INSERT INTO allowed (id, name, payload) VALUES (2, 'beta', NULL)`,
		`INSERT INTO allowed (id, name, payload) VALUES (3, 'gamma', X'FFFE')`,
		`INSERT INTO secret (id, name) VALUES (1, 'topsecret')`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}
}

func openManager(t *testing.T, cfg *config.Config) *Manager {
	t.Helper()
	m, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return m
}

func TestSQLiteQueryPolicy(t *testing.T) {
	path := t.TempDir() + "/test.db"
	seedSQLite(t, path)
	cfg := &config.Config{
		Datasources: []config.Source{{
			Name:        "local",
			Driver:      "sqlite",
			DSN:         path,
			ReadOnly:    true,
			AllowTables: []string{"allowed"},
			Timeout:     5 * time.Second,
		}},
	}
	m := openManager(t, cfg)
	if got := m.Names(); len(got) != 1 || got[0] != "local" {
		t.Fatalf("Names() = %v", got)
	}
	if got := m.DefaultName(); got != "local" {
		t.Fatalf("DefaultName() = %q", got)
	}
	if !m.IsReadOnly("local") {
		t.Fatalf("IsReadOnly(local) = false")
	}

	out, err := m.Execute(context.Background(), "local", "SELECT id, name, payload FROM allowed ORDER BY id", 10)
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	qr, ok := out.(QueryResult)
	if !ok {
		t.Fatalf("result type = %T, want QueryResult", out)
	}
	if strings.Join(qr.Columns, ",") != "id,name,payload" {
		t.Fatalf("columns = %v", qr.Columns)
	}
	if qr.RowCount != 3 || len(qr.Rows) != 3 || qr.Truncated {
		t.Fatalf("row_count=%d rows=%d truncated=%v", qr.RowCount, len(qr.Rows), qr.Truncated)
	}
	if id, ok := qr.Rows[0][0].(int64); !ok || id != 1 {
		t.Fatalf("row0 id = %#v", qr.Rows[0][0])
	}
	if qr.Rows[0][1] != "alpha" || qr.Rows[0][2] != "bin" {
		t.Fatalf("row0 = %#v", qr.Rows[0])
	}
	if qr.Rows[1][2] != nil {
		t.Fatalf("row1 payload = %#v, want nil", qr.Rows[1][2])
	}
	if qr.Rows[2][2] != "base64://4=" {
		t.Fatalf("row2 payload = %#v", qr.Rows[2][2])
	}
	if _, err := json.Marshal(out); err != nil {
		t.Fatalf("json.Marshal result: %v", err)
	}

	// Empty datasource name resolves to the default.
	if _, err := m.Execute(context.Background(), "", "SELECT 1", 10); err != nil {
		t.Fatalf("select via default: %v", err)
	}

	// Write statements are rejected in read-only mode by the guard.
	_, err = m.Execute(context.Background(), "local", "INSERT INTO allowed (name) VALUES ('x')", 10)
	var rej *sqlguard.Rejection
	if !errors.As(err, &rej) || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("insert error = %v, want read-only rejection", err)
	}
	_, err = m.Execute(context.Background(), "local", "PRAGMA table_info(allowed)", 10)
	if !errors.As(err, &rej) {
		t.Fatalf("pragma error = %v, want rejection", err)
	}

	// Table whitelist blocks unlisted tables before execution.
	_, err = m.Execute(context.Background(), "local", "SELECT * FROM secret", 10)
	if !errors.As(err, &rej) || !strings.Contains(err.Error(), "not allowed by allow_tables") {
		t.Fatalf("secret error = %v, want allow_tables rejection", err)
	}
	_, err = m.Execute(context.Background(), "local", "SELECT * FROM allowed JOIN secret ON allowed.id = secret.id", 10)
	if !errors.As(err, &rej) {
		t.Fatalf("join secret error = %v, want rejection", err)
	}

	// Database errors are returned without datasource details.
	_, err = m.Execute(context.Background(), "local", "SELECT nonexistent_column FROM allowed", 10)
	if err == nil || !strings.Contains(err.Error(), "no such column") {
		t.Fatalf("missing column error = %v", err)
	}
	if strings.Contains(err.Error(), path) {
		t.Fatalf("error leaks sqlite path: %v", err)
	}

	// Argument validation.
	if _, err := m.Execute(context.Background(), "missing", "SELECT 1", 10); err == nil || !strings.Contains(err.Error(), "unknown datasource") {
		t.Fatalf("unknown datasource error = %v", err)
	}
	if _, err := m.Execute(context.Background(), "local", "   ", 10); err == nil || !strings.Contains(err.Error(), "sql is required") {
		t.Fatalf("empty sql error = %v", err)
	}
	if _, err := m.Execute(context.Background(), "local", "SELECT 1", 0); err == nil {
		t.Fatalf("maxRows 0 accepted")
	}
	if _, err := m.Execute(context.Background(), "local", "SELECT 1", MaxRowsLimit+1); err == nil {
		t.Fatalf("maxRows over limit accepted")
	}
}

func TestSQLiteWrites(t *testing.T) {
	path := t.TempDir() + "/write.db"
	seedSQLite(t, path)
	cfg := &config.Config{
		DefaultDatasource: "local",
		Datasources: []config.Source{
			{
				Name:        "local",
				Driver:      "sqlite",
				DSN:         path,
				ReadOnly:    false,
				AllowTables: []string{"allowed"},
				Timeout:     5 * time.Second,
			},
			{
				Name:     "open",
				Driver:   "sqlite",
				DSN:      path,
				ReadOnly: false,
				Timeout:  5 * time.Second,
			},
		},
	}
	m := openManager(t, cfg)

	out, err := m.Execute(context.Background(), "local", "INSERT INTO allowed (name, payload) VALUES ('delta', NULL)", 10)
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	er, ok := out.(ExecResult)
	if !ok {
		t.Fatalf("insert result type = %T, want ExecResult", out)
	}
	if er.RowsAffected != 1 || er.LastInsertID == nil || *er.LastInsertID != 4 {
		t.Fatalf("insert result = %#v", er)
	}

	out, err = m.Execute(context.Background(), "local", "UPDATE allowed SET name = 'ALPHA' WHERE id = 1", 10)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if er = out.(ExecResult); er.RowsAffected != 1 {
		t.Fatalf("update affected = %d", er.RowsAffected)
	}

	out, err = m.Execute(context.Background(), "local", "DELETE FROM allowed WHERE id = 2", 10)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if er = out.(ExecResult); er.RowsAffected != 1 {
		t.Fatalf("delete affected = %d", er.RowsAffected)
	}

	// RETURNING turns a write into a query result.
	out, err = m.Execute(context.Background(), "local", "INSERT INTO allowed (name) VALUES ('echo') RETURNING id, name", 10)
	if err != nil {
		t.Fatalf("insert returning: %v", err)
	}
	qr, ok := out.(QueryResult)
	if !ok || qr.RowCount != 1 || qr.Rows[0][1] != "echo" {
		t.Fatalf("insert returning result = %#v (%T)", out, out)
	}

	// Whitelist still applies to writes.
	_, err = m.Execute(context.Background(), "local", "INSERT INTO secret (name) VALUES ('x')", 10)
	var rej *sqlguard.Rejection
	if !errors.As(err, &rej) {
		t.Fatalf("secret insert error = %v, want rejection", err)
	}
	_, err = m.Execute(context.Background(), "local", "WITH secret AS (SELECT 1) INSERT INTO secret (name) VALUES ('x')", 10)
	if !errors.As(err, &rej) || !strings.Contains(err.Error(), "not allowed by allow_tables") {
		t.Fatalf("CTE secret insert error = %v, want allow_tables rejection", err)
	}
	out, err = m.Execute(context.Background(), "open", "SELECT COUNT(*) FROM secret", 10)
	if err != nil {
		t.Fatalf("count secret: %v", err)
	}
	qr = out.(QueryResult)
	if qr.Rows[0][0] != int64(1) {
		t.Fatalf("secret rows after rejected CTE insert = %#v, want 1", qr.Rows[0][0])
	}

	// No whitelist: DDL is allowed with readonly=false.
	for _, stmt := range []string{
		"CREATE TABLE later (id INTEGER PRIMARY KEY, v TEXT)",
		"CREATE INDEX idx_later_v ON later (v)",
		"ALTER TABLE later ADD COLUMN w TEXT",
		"INSERT INTO later (v, w) VALUES ('x', 'y')",
		"DROP TABLE later",
	} {
		if _, err := m.Execute(context.Background(), "open", stmt, 10); err != nil {
			t.Fatalf("open exec %q: %v", stmt, err)
		}
	}

	// Multi-statement payloads are rejected.
	_, err = m.Execute(context.Background(), "open", "SELECT 1; SELECT 2", 10)
	if !errors.As(err, &rej) {
		t.Fatalf("multi-statement error = %v, want rejection", err)
	}

	// Database errors surface as ordinary errors.
	_, err = m.Execute(context.Background(), "open", "SELECT * FROM missing_table", 10)
	if err == nil || !strings.Contains(err.Error(), "no such table") {
		t.Fatalf("missing table error = %v", err)
	}
}

func TestSQLiteTruncationAndLimits(t *testing.T) {
	path := t.TempDir() + "/limits.db"
	seedSQLite(t, path)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	long := strings.Repeat("a", 5000)
	if _, err := db.Exec("INSERT INTO allowed (id, name, payload) VALUES (10, ?, NULL)", long); err != nil {
		db.Close()
		t.Fatalf("insert long: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE wide (id INTEGER PRIMARY KEY, a TEXT, b TEXT, c TEXT, d TEXT, e TEXT)`); err != nil {
		db.Close()
		t.Fatalf("create wide: %v", err)
	}
	filler := strings.Repeat("x", 3000)
	tx, err := db.Begin()
	if err != nil {
		db.Close()
		t.Fatalf("begin: %v", err)
	}
	for i := 0; i < 100; i++ {
		if _, err := tx.Exec("INSERT INTO wide (a, b, c, d, e) VALUES (?, ?, ?, ?, ?)", filler, filler, filler, filler, filler); err != nil {
			tx.Rollback()
			db.Close()
			t.Fatalf("insert wide: %v", err)
		}
	}
	if err := tx.Commit(); err != nil {
		db.Close()
		t.Fatalf("commit: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}

	cfg := &config.Config{
		Datasources: []config.Source{{
			Name:     "local",
			Driver:   "sqlite",
			DSN:      path,
			ReadOnly: true,
			Timeout:  10 * time.Second,
		}},
	}
	m := openManager(t, cfg)

	// Row limit: 4 rows exist, max 2 -> truncated.
	out, err := m.Execute(context.Background(), "local", "SELECT id FROM allowed ORDER BY id", 2)
	if err != nil {
		t.Fatalf("select row limit: %v", err)
	}
	qr := out.(QueryResult)
	if qr.RowCount != 2 || len(qr.Rows) != 2 || !qr.Truncated {
		t.Fatalf("row limit result = %#v", qr)
	}

	// Exact row count is not truncated.
	out, err = m.Execute(context.Background(), "local", "SELECT id FROM allowed ORDER BY id", 4)
	if err != nil {
		t.Fatalf("select exact: %v", err)
	}
	qr = out.(QueryResult)
	if qr.RowCount != 4 || qr.Truncated {
		t.Fatalf("exact result = %#v", qr)
	}

	// Large cell is truncated with valid UTF-8.
	out, err = m.Execute(context.Background(), "local", "SELECT name FROM allowed WHERE id = 10", 1)
	if err != nil {
		t.Fatalf("select long: %v", err)
	}
	qr = out.(QueryResult)
	cell, ok := qr.Rows[0][0].(string)
	if !ok || len(cell) > maxCellBytes+len("...(truncated)") || !strings.HasSuffix(cell, "...(truncated)") {
		t.Fatalf("long cell len=%d suffix=%q", len(cell), cell[len(cell)-20:])
	}

	// Aggregate byte cap stops before 100 wide rows.
	out, err = m.Execute(context.Background(), "local", "SELECT a, b, c, d, e FROM wide", 100)
	if err != nil {
		t.Fatalf("select wide: %v", err)
	}
	qr = out.(QueryResult)
	if !qr.Truncated || qr.RowCount >= 100 || qr.RowCount == 0 {
		t.Fatalf("wide result rows=%d truncated=%v", qr.RowCount, qr.Truncated)
	}
}

func TestSQLiteTimeout(t *testing.T) {
	path := t.TempDir() + "/timeout.db"
	seedSQLite(t, path)
	cfg := &config.Config{
		Datasources: []config.Source{{
			Name:     "local",
			Driver:   "sqlite",
			DSN:      path,
			ReadOnly: true,
			Timeout:  200 * time.Millisecond,
		}},
	}
	m := openManager(t, cfg)

	start := time.Now()
	_, err := m.Execute(context.Background(), "local", "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c) SELECT count(*) FROM c", 10)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("timeout error = %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("timeout took %s", elapsed)
	}

	out, err := m.Execute(context.Background(), "local", "SELECT 1", 10)
	if err != nil {
		t.Fatalf("select after timeout: %v", err)
	}
	if qr := out.(QueryResult); qr.RowCount != 1 {
		t.Fatalf("after timeout row_count = %d", qr.RowCount)
	}
}

func TestOpenValidation(t *testing.T) {
	cases := []struct {
		name string
		cfg  *config.Config
		want string
	}{
		{name: "nil", cfg: nil, want: "no datasources configured"},
		{name: "empty", cfg: &config.Config{}, want: "no datasources configured"},
		{
			name: "duplicate",
			cfg: &config.Config{Datasources: []config.Source{
				{Name: "a", Driver: "sqlite", DSN: ":memory:", Timeout: time.Second},
				{Name: "a", Driver: "sqlite", DSN: ":memory:", Timeout: time.Second},
			}},
			want: "duplicated",
		},
		{
			name: "default missing",
			cfg: &config.Config{
				DefaultDatasource: "nope",
				Datasources:       []config.Source{{Name: "a", Driver: "sqlite", DSN: ":memory:", Timeout: time.Second}},
			},
			want: "not defined",
		},
		{
			name: "missing timeout",
			cfg: &config.Config{Datasources: []config.Source{
				{Name: "a", Driver: "sqlite", DSN: ":memory:"},
			}},
			want: "timeout must be positive",
		},
		{
			name: "bad driver",
			cfg: &config.Config{Datasources: []config.Source{
				{Name: "a", Driver: "oracle", DSN: "x", Timeout: time.Second},
			}},
			want: "unsupported driver",
		},
		{
			name: "bad mysql dsn",
			cfg: &config.Config{Datasources: []config.Source{
				{Name: "a", Driver: "mysql", DSN: "user:secretpw@tcp(", Timeout: time.Second},
			}},
			want: "invalid mysql dsn",
			// The password must not appear in the error.
		},
		{
			name: "bad postgres dsn",
			cfg: &config.Config{Datasources: []config.Source{
				{Name: "a", Driver: "postgresql", DSN: "postgres://user:secretpw@%zz/db", Timeout: time.Second},
			}},
			want: "invalid postgresql dsn",
		},
		{
			name: "invalid allow_tables",
			cfg: &config.Config{Datasources: []config.Source{
				{Name: "a", Driver: "sqlite", DSN: ":memory:", AllowTables: []string{"a.b.c"}, Timeout: time.Second},
			}},
			want: "sqlguard",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, err := Open(tc.cfg)
			if err == nil {
				_ = m.Close()
				t.Fatalf("Open succeeded, want error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) && tc.want != "sqlguard" {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "secretpw") {
				t.Fatalf("error leaks password: %v", err)
			}
			if tc.name == "invalid allow_tables" && !strings.Contains(err.Error(), "must be a table or schema.table name") {
				t.Fatalf("error = %v, want allow_tables format error", err)
			}
		})
	}
}

func TestIsUnsupportedMySQLReadOnly(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "unknown system variable", err: &mysql.MySQLError{Number: 1193, Message: "Unknown system variable 'TRANSACTION'"}, want: true},
		{name: "syntax error", err: &mysql.MySQLError{Number: 1064, Message: "syntax error"}, want: true},
		{name: "access denied", err: &mysql.MySQLError{Number: 1045, Message: "Access denied"}, want: false},
		{name: "other error", err: errors.New("connection reset"), want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isUnsupportedMySQLReadOnly(tc.err); got != tc.want {
				t.Fatalf("isUnsupportedMySQLReadOnly(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
