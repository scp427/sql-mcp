// Package dbexec owns database connections, applies SQL policies and executes
// single statements for each configured datasource.
package dbexec

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"math"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"

	"sql-mcp/internal/config"
	"sql-mcp/internal/redact"
	"sql-mcp/internal/sqlguard"
)

const (
	// DefaultMaxRows is used when a caller does not pass max_rows.
	DefaultMaxRows = 100
	// MaxRowsLimit caps rows returned in one response.
	MaxRowsLimit = 1000

	maxCellBytes   = 4096
	maxOutputBytes = 256 * 1024
)

// QueryResult is the JSON shape returned for statements with result sets.
type QueryResult struct {
	Columns   []string `json:"columns"`
	Rows      [][]any  `json:"rows"`
	RowCount  int      `json:"row_count"`
	Truncated bool     `json:"truncated"`
}

// ExecResult is the JSON shape returned for statements without result sets.
type ExecResult struct {
	RowsAffected int64  `json:"rows_affected"`
	LastInsertID *int64 `json:"last_insert_id,omitempty"`
}

type source struct {
	name             string
	driver           string
	readOnly         bool
	timeout          time.Duration
	checker          *sqlguard.Checker
	db               *sql.DB
	redactor         *redact.Redactor
	readOnlyWarnOnce sync.Once
}

// Manager owns all configured datasources.
type Manager struct {
	sources     map[string]*source
	order       []string
	defaultName string
}

// Open validates every datasource and opens its connection pool. It does not
// ping the database, so the MCP server can start while a database is down.
func Open(cfg *config.Config) (*Manager, error) {
	if cfg == nil || len(cfg.Datasources) == 0 {
		return nil, fmt.Errorf("no datasources configured")
	}
	m := &Manager{sources: make(map[string]*source, len(cfg.Datasources))}
	var opened []*sql.DB
	cleanup := func() {
		for _, db := range opened {
			_ = db.Close()
		}
	}

	for _, cs := range cfg.Datasources {
		if _, dup := m.sources[cs.Name]; dup {
			cleanup()
			return nil, fmt.Errorf("datasource %q is duplicated", cs.Name)
		}
		src, err := openSource(cs)
		if err != nil {
			cleanup()
			return nil, err
		}
		m.sources[src.name] = src
		m.order = append(m.order, src.name)
		opened = append(opened, src.db)
	}

	def := cfg.DefaultSourceName()
	if def != "" {
		if _, ok := m.sources[def]; !ok {
			cleanup()
			return nil, fmt.Errorf("default datasource %q is not defined", def)
		}
	}
	m.defaultName = def
	return m, nil
}

func openSource(cs config.Source) (*source, error) {
	var dialect sqlguard.Dialect
	var driverName string
	switch cs.Driver {
	case "mysql":
		dialect = sqlguard.MySQL
		driverName = "mysql"
	case "postgresql":
		dialect = sqlguard.Postgres
		driverName = "pgx"
	case "sqlite":
		dialect = sqlguard.SQLite
		driverName = "sqlite"
	default:
		return nil, fmt.Errorf("datasource %q: unsupported driver %q", cs.Name, cs.Driver)
	}

	timeout := cs.Timeout
	if timeout <= 0 {
		return nil, fmt.Errorf("datasource %q: timeout must be positive", cs.Name)
	}

	redactor := redact.Build(cs.Driver, cs.DSN, cs.Database)

	switch cs.Driver {
	case "mysql":
		if _, err := mysql.ParseDSN(cs.DSN); err != nil {
			return nil, fmt.Errorf("datasource %q: invalid mysql dsn: %s", cs.Name, redactor.String(err.Error()))
		}
	case "postgresql":
		if _, err := pgx.ParseConfig(cs.DSN); err != nil {
			return nil, fmt.Errorf("datasource %q: invalid postgresql dsn: %s", cs.Name, redactor.String(err.Error()))
		}
	}

	checker, err := sqlguard.NewChecker(dialect, sqlguard.Policy{
		ReadOnly:       cs.ReadOnly,
		Database:       cs.Database,
		AllowDatabases: cs.AllowDatabases,
		AllowTables:    cs.AllowTables,
	})
	if err != nil {
		return nil, fmt.Errorf("datasource %q: %w", cs.Name, err)
	}

	db, err := sql.Open(driverName, cs.DSN)
	if err != nil {
		return nil, fmt.Errorf("datasource %q: open: %s", cs.Name, redactor.String(err.Error()))
	}
	if cs.Driver == "sqlite" {
		// A single connection keeps :memory: databases consistent and avoids
		// SQLITE_BUSY between pooled connections.
		db.SetMaxOpenConns(1)
	}

	return &source{
		name:     cs.Name,
		driver:   cs.Driver,
		readOnly: cs.ReadOnly,
		timeout:  timeout,
		checker:  checker,
		db:       db,
		redactor: redactor,
	}, nil
}

// Close closes every connection pool.
func (m *Manager) Close() error {
	var errs []error
	for _, db := range m.allDBs() {
		if err := db.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (m *Manager) allDBs() []*sql.DB {
	dbs := make([]*sql.DB, 0, len(m.order))
	for _, name := range m.order {
		dbs = append(dbs, m.sources[name].db)
	}
	return dbs
}

// Names returns datasource aliases in configuration order.
func (m *Manager) Names() []string {
	out := make([]string, len(m.order))
	copy(out, m.order)
	return out
}

// DefaultName returns the default datasource alias, or "" when none is chosen.
func (m *Manager) DefaultName() string {
	return m.defaultName
}

// IsReadOnly reports the read-only policy for a datasource alias.
func (m *Manager) IsReadOnly(name string) bool {
	if src, ok := m.sources[name]; ok {
		return src.readOnly
	}
	return false
}

// Execute runs one SQL statement against the selected datasource.
func (m *Manager) Execute(ctx context.Context, sourceName, sqlText string, maxRows int) (any, error) {
	if strings.TrimSpace(sqlText) == "" {
		return nil, fmt.Errorf("sql is required")
	}
	if maxRows < 1 || maxRows > MaxRowsLimit {
		return nil, fmt.Errorf("max_rows must be between 1 and %d", MaxRowsLimit)
	}
	if sourceName == "" {
		sourceName = m.defaultName
		if sourceName == "" {
			return nil, fmt.Errorf("datasource is required; available: %s", strings.Join(m.Names(), ", "))
		}
	}
	src, ok := m.sources[sourceName]
	if !ok {
		return nil, fmt.Errorf("unknown datasource %q; available: %s", sourceName, strings.Join(m.Names(), ", "))
	}

	inspection, err := src.checker.Inspect(sqlText)
	if err != nil {
		return nil, err
	}

	qctx, cancel := context.WithTimeout(ctx, src.timeout)
	defer cancel()

	conn, err := src.db.Conn(qctx)
	if err != nil {
		return nil, src.wrapErr(qctx, err)
	}
	defer conn.Close()

	if src.readOnly {
		if err := src.enableReadOnlySession(qctx, conn); err != nil {
			return nil, err
		}
	}

	if inspection.Query {
		return src.runQuery(qctx, conn, sqlText, maxRows)
	}
	return src.runExec(qctx, conn, sqlText)
}

func (s *source) enableReadOnlySession(ctx context.Context, conn *sql.Conn) error {
	switch s.driver {
	case "mysql":
		return s.enableMySQLReadOnlySession(ctx, conn)
	case "postgresql":
		return s.execReadOnlyStatement(ctx, conn, "SET default_transaction_read_only = on")
	case "sqlite":
		return s.execReadOnlyStatement(ctx, conn, "PRAGMA query_only = ON")
	default:
		return fmt.Errorf("read-only session is not supported for driver %q", s.driver)
	}
}

func (s *source) execReadOnlyStatement(ctx context.Context, conn *sql.Conn, stmt string) error {
	if _, err := conn.ExecContext(ctx, stmt); err != nil {
		return fmt.Errorf("enable read-only session: %w", s.wrapErr(ctx, err))
	}
	return nil
}

func (s *source) enableMySQLReadOnlySession(ctx context.Context, conn *sql.Conn) error {
	var err error
	for _, stmt := range []string{"SET SESSION TRANSACTION READ ONLY", "SET SESSION tx_read_only = 1"} {
		if _, err = conn.ExecContext(ctx, stmt); err == nil {
			return nil
		}
		if !isUnsupportedMySQLReadOnly(err) {
			return fmt.Errorf("enable read-only session: %w", s.wrapErr(ctx, err))
		}
	}
	// MySQL 5.5 and some compatible servers have no session-level read-only mode.
	// The SQL guard still rejects writes before execution; surface the reduced
	// defense in depth instead of failing every read query.
	s.readOnlyWarnOnce.Do(func() {
		log.Printf("sql-mcp: datasource %q: server does not support session read-only mode; relying on SQL guard and database account permissions", s.name)
	})
	return nil
}

func isUnsupportedMySQLReadOnly(err error) bool {
	var mysqlErr *mysql.MySQLError
	if !errors.As(err, &mysqlErr) {
		return false
	}
	return mysqlErr.Number == 1193 || mysqlErr.Number == 1064
}

func (s *source) wrapErr(ctx context.Context, err error) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("query timed out after %s", s.timeout)
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return fmt.Errorf("query canceled")
	}
	return errors.New(s.redactor.String(err.Error()))
}

func (s *source) runQuery(ctx context.Context, conn *sql.Conn, sqlText string, maxRows int) (any, error) {
	qctx, cancel := context.WithCancel(ctx)
	defer cancel()

	rows, err := conn.QueryContext(qctx, sqlText)
	if err != nil {
		return nil, s.wrapErr(ctx, err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return nil, s.wrapErr(ctx, err)
	}
	result := QueryResult{
		Columns: cols,
		Rows:    make([][]any, 0),
	}
	approxBytes := 0
	truncated := false

	for rows.Next() {
		if len(result.Rows) >= maxRows || approxBytes >= maxOutputBytes {
			truncated = true
			break
		}
		raw := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range raw {
			ptrs[i] = &raw[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, s.wrapErr(ctx, err)
		}
		row := make([]any, len(cols))
		for i, v := range raw {
			cell := normalizeCell(v)
			row[i] = cell
			approxBytes += approxCellSize(cell)
		}
		result.Rows = append(result.Rows, row)
	}

	if truncated {
		cancel()
	} else if err := rows.Err(); err != nil {
		return nil, s.wrapErr(ctx, err)
	}
	result.RowCount = len(result.Rows)
	result.Truncated = truncated
	return result, nil
}

func (s *source) runExec(ctx context.Context, conn *sql.Conn, sqlText string) (any, error) {
	out, err := conn.ExecContext(ctx, sqlText)
	if err != nil {
		return nil, s.wrapErr(ctx, err)
	}
	affected, err := out.RowsAffected()
	if err != nil {
		return nil, s.wrapErr(ctx, err)
	}
	result := ExecResult{RowsAffected: affected}
	// PostgreSQL does not support LastInsertId; its error is expected.
	if id, idErr := out.LastInsertId(); idErr == nil {
		result.LastInsertID = &id
	}
	return result, nil
}

func normalizeCell(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case []byte:
		if utf8.Valid(x) {
			return truncateString(string(x))
		}
		return "base64:" + truncateString(base64.StdEncoding.EncodeToString(x))
	case sql.RawBytes:
		return normalizeCell([]byte(x))
	case string:
		return truncateString(x)
	case time.Time:
		return x.Format(time.RFC3339Nano)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return fmt.Sprintf("%v", x)
		}
		return x
	case float32:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return fmt.Sprintf("%v", x)
		}
		return x
	default:
		return x
	}
}

func truncateString(s string) string {
	if len(s) <= maxCellBytes {
		return s
	}
	cut := maxCellBytes
	for cut > 0 && !utf8.ValidString(s[:cut]) {
		cut--
	}
	return s[:cut] + "...(truncated)"
}

func approxCellSize(v any) int {
	switch x := v.(type) {
	case nil:
		return 4
	case string:
		return len(x) + 3
	case bool:
		return 5
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return 20
	case float32, float64:
		return 24
	default:
		return 16
	}
}
