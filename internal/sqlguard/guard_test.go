package sqlguard

import (
	"errors"
	"strings"
	"testing"
)

func mustChecker(t *testing.T, d Dialect, p Policy) *Checker {
	t.Helper()
	c, err := NewChecker(d, p)
	if err != nil {
		t.Fatalf("NewChecker(%s): %v", d, err)
	}
	return c
}

func TestReadOnlyAllowsListedStatements(t *testing.T) {
	cases := []struct {
		d   Dialect
		sql string
	}{
		{MySQL, "SELECT 1"},
		{MySQL, "select * from t"},
		{MySQL, "SHOW TABLES"},
		{MySQL, "SHOW CREATE TABLE t"},
		{MySQL, "DESCRIBE t"},
		{MySQL, "DESC t"},
		{MySQL, "EXPLAIN SELECT * FROM t"},
		{MySQL, "EXPLAIN ANALYZE SELECT * FROM t"},
		{MySQL, "WITH c AS (SELECT 1) SELECT * FROM c"},
		{MySQL, "SELECT 'DROP TABLE x; DELETE'"},
		{MySQL, "SELECT 1; -- trailing comment"},
		{MySQL, "SELECT 1 /* ; DELETE */"},
		{MySQL, "SELECT 1 # trailing comment\n"},
		{MySQL, "SELECT 1--2"},
		{MySQL, "(SELECT 1)"},
		{Postgres, "SELECT 1"},
		{Postgres, "SHOW search_path"},
		{Postgres, "EXPLAIN (ANALYZE, BUFFERS) SELECT 1"},
		{Postgres, "WITH RECURSIVE t(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM t WHERE n < 3) SELECT * FROM t"},
		{Postgres, "SELECT $x$ DROP TABLE t; $x$"},
		{Postgres, "SELECT E'\\''"},
		{Postgres, "(SELECT 1)"},
		{Postgres, "/*! this is just a comment in postgres */ SELECT 1"},
		{SQLite, "SELECT * FROM t"},
		{SQLite, "WITH c AS (SELECT 1) SELECT * FROM c"},
		{SQLite, "EXPLAIN QUERY PLAN SELECT * FROM t"},
		{SQLite, `SELECT "x" FROM [t]`},
	}
	for _, tc := range cases {
		c := mustChecker(t, tc.d, Policy{ReadOnly: true})
		if _, err := c.Inspect(tc.sql); err != nil {
			t.Errorf("%s: expected allowed, got %v: %s", tc.d, err, tc.sql)
		}
	}
}

func TestReadOnlyRejectsMutatingStatements(t *testing.T) {
	cases := []struct {
		d   Dialect
		sql string
	}{
		{MySQL, "INSERT INTO t VALUES (1)"},
		{MySQL, "UPDATE t SET a = 1"},
		{MySQL, "DELETE FROM t"},
		{MySQL, "CREATE TABLE t (id INT)"},
		{MySQL, "DROP TABLE t"},
		{MySQL, "ALTER TABLE t ADD COLUMN a INT"},
		{MySQL, "TRUNCATE TABLE t"},
		{MySQL, "REPLACE INTO t VALUES (1)"},
		{MySQL, "PRAGMA query_only = OFF"},
		{MySQL, "SELECT * INTO OUTFILE '/tmp/x' FROM t"},
		{MySQL, "SELECT * INTO newt FROM t"},
		{MySQL, "WITH c AS (SELECT 1) DELETE FROM t"},
		{MySQL, "WITH c AS (DELETE FROM t RETURNING *) SELECT * FROM c"},
		{MySQL, "WITH c AS (SELECT 1) INSERT INTO t SELECT * FROM c"},
		{MySQL, "WITH c AS (SELECT 1) UPDATE t SET a = 1"},
		{MySQL, "EXPLAIN DELETE FROM t"},
		{MySQL, "EXPLAIN ANALYZE INSERT INTO t VALUES (1)"},
		{MySQL, "/*!50000 DROP TABLE t */"},
		{MySQL, "SELECT 1; SELECT 2"},
		{MySQL, "SELECT 1; DROP TABLE t"},
		{MySQL, "SELECT 1;;"},
		{MySQL, "VALUES (1)"},
		{MySQL, "TABLE t"},
		{MySQL, "VACUUM"},
		{MySQL, "START TRANSACTION"},
		{MySQL, "USE otherdb"},
		{MySQL, "CALL proc()"},
		{MySQL, "SET @x = 1"},
		{MySQL, ""},
		{MySQL, "   "},
		{MySQL, "; SELECT 1"},
		{MySQL, "-- only a comment"},
		{MySQL, "SELECT 'unterminated"},
		{MySQL, "SELECT 1 /* unterminated"},
		{Postgres, "EXPLAIN PRAGMA table_info(t)"},
		{Postgres, "EXPLAIN ANALYZE UPDATE t SET a = 1"},
		{Postgres, "SELECT * INTO newt FROM t"},
		{SQLite, "PRAGMA table_info(t)"},
		{SQLite, "PRAGMA query_only = OFF"},
		{SQLite, "ATTACH DATABASE 'x.db' AS x"},
		{SQLite, "EXPLAIN DELETE FROM t"},
	}
	for _, tc := range cases {
		c := mustChecker(t, tc.d, Policy{ReadOnly: true})
		if _, err := c.Inspect(tc.sql); err == nil {
			t.Errorf("%s: expected rejection: %s", tc.d, tc.sql)
		} else {
			var r *Rejection
			if !errors.As(err, &r) || !strings.HasPrefix(err.Error(), "SQL rejected:") {
				t.Errorf("%s: expected rejection error, got %T %v", tc.d, err, err)
			}
		}
	}
}

func TestDialectLexingAffectsGuard(t *testing.T) {
	allowedOnly := func(d Dialect) *Checker {
		return mustChecker(t, d, Policy{AllowTables: []string{"allowed"}})
	}

	// In MySQL, "--" without following whitespace is two minus operators, not a comment.
	if _, err := allowedOnly(MySQL).Inspect("SELECT 1--2 FROM secret"); err == nil {
		t.Error("mysql: FROM secret after --2 should be inspected")
	}
	// In PostgreSQL the same text is a comment, so there is no table reference.
	if _, err := allowedOnly(Postgres).Inspect("SELECT 1--2 FROM secret"); err != nil {
		t.Errorf("postgres: -- comment should hide text, got %v", err)
	}
	// MySQL "#" comment.
	if _, err := allowedOnly(MySQL).Inspect("SELECT 1 # FROM secret\n FROM allowed"); err != nil {
		t.Errorf("mysql # comment: %v", err)
	}
	// PostgreSQL "#>" operator is not a comment.
	if _, err := allowedOnly(Postgres).Inspect("SELECT data #> '{a}' FROM secret"); err == nil {
		t.Error("postgres: #> operator must not hide following FROM")
	}
	// PostgreSQL dollar-quoted string hides semicolons and table names.
	if _, err := allowedOnly(Postgres).Inspect("SELECT $$ FROM secret; DROP TABLE x $$ FROM allowed"); err != nil {
		t.Errorf("postgres dollar quote: %v", err)
	}
	// PostgreSQL E-string escapes a quote; the real FROM secret must be checked.
	if _, err := allowedOnly(Postgres).Inspect(`SELECT E'\'' FROM secret`); err == nil {
		t.Error("postgres E-string: real FROM secret must be rejected")
	}
	// MySQL backslash escapes the closing quote, so the string is unterminated.
	if _, err := allowedOnly(MySQL).Inspect(`SELECT 'a\' FROM secret`); err == nil {
		t.Error("mysql backslash string should be rejected as unterminated")
	}
	// PostgreSQL standard string ends at the second quote; FROM secret is visible.
	if _, err := allowedOnly(Postgres).Inspect(`SELECT 'a\' FROM secret`); err == nil {
		t.Error("postgres standard string: FROM secret must be rejected")
	}
	// Doubled quote escape.
	if _, err := allowedOnly(MySQL).Inspect("SELECT 'it''s' FROM allowed"); err != nil {
		t.Errorf("mysql doubled quote: %v", err)
	}
	// Executable comment rejected in MySQL, harmless comment in PostgreSQL.
	if _, err := mustChecker(t, MySQL, Policy{}).Inspect("/*!50000 DROP TABLE secret */"); err == nil {
		t.Error("mysql executable comment must be rejected")
	}
	if _, err := mustChecker(t, Postgres, Policy{}).Inspect("/*!50000 DROP TABLE secret */ SELECT 1"); err != nil {
		t.Errorf("postgres block comment: %v", err)
	}
	// Nested block comments are valid in PostgreSQL but not MySQL. In MySQL the
	// first */ closes the comment, exposing the semicolon and second statement.
	const nested = "SELECT 1 /* /* */ ; DROP TABLE secret -- */"
	if _, err := mustChecker(t, Postgres, Policy{}).Inspect(nested); err != nil {
		t.Errorf("postgres nested comment: %v", err)
	}
	if _, err := mustChecker(t, MySQL, Policy{}).Inspect(nested); err == nil {
		t.Error("mysql non-nested comment must expose the second statement")
	}
}

func TestTableAllowlist(t *testing.T) {
	allowed := []struct {
		d   Dialect
		sql string
	}{
		{MySQL, "SELECT * FROM allowed"},
		{MySQL, "SELECT * FROM allowed a JOIN allowed b ON a.id = b.id"},
		{MySQL, "SELECT * FROM (SELECT * FROM allowed) x"},
		{MySQL, "SELECT * FROM allowed WHERE note = 'a, FROM secret'"},
		{MySQL, "SELECT * FROM generate_series(1,3)"},
		{MySQL, "WITH c AS (SELECT * FROM allowed) SELECT * FROM c"},
		{MySQL, "WITH allowed AS (SELECT 1) SELECT * FROM allowed"},
		{MySQL, "WITH a AS (SELECT * FROM allowed), b AS (SELECT * FROM a) SELECT * FROM b"},
		{MySQL, "SELECT EXTRACT(YEAR FROM created_at), TRIM(BOTH 'x' FROM name), SUBSTRING(name FROM 1) FROM allowed"},
		{MySQL, "SHOW TABLES"},
		{MySQL, "SHOW CREATE TABLE allowed"},
		{MySQL, "DESCRIBE allowed"},
		{MySQL, "DESC allowed"},
		{MySQL, "EXPLAIN allowed"},
		{MySQL, "EXPLAIN SELECT * FROM allowed"},
		{MySQL, "SELECT * FROM `allowed`"},
		{MySQL, "SELECT * FROM allowed FOR UPDATE"},
		{MySQL, "INSERT INTO allowed (a) VALUES (1) ON DUPLICATE KEY UPDATE a = 2"},
		{MySQL, "SELECT * FROM allowed WHERE id IN (SELECT id FROM allowed)"},
		{MySQL, "CREATE VIEW allowed_view AS SELECT * FROM allowed"},
		{MySQL, "DROP VIEW allowed_view"},
		{MySQL, "CREATE TABLE allowed LIKE allowed"},
		{MySQL, "CREATE TABLE allowed (LIKE allowed)"},
		{MySQL, "CREATE INDEX idx_btree USING btree ON allowed (id)"},
		{MySQL, "CREATE TABLE allowed (id INT ON UPDATE CURRENT_TIMESTAMP)"},
		{MySQL, "CREATE TABLE allowed (name TEXT CHECK (name LIKE 'a%'))"},
		{Postgres, "CREATE MATERIALIZED VIEW allowed_mv AS SELECT * FROM allowed"},
		{Postgres, "REFRESH MATERIALIZED VIEW allowed_mv"},
		{Postgres, "DROP MATERIALIZED VIEW allowed_mv"},
		{Postgres, "CREATE TRIGGER tr AFTER UPDATE ON allowed FOR EACH ROW EXECUTE FUNCTION f()"},
		{Postgres, "DROP TRIGGER tr ON allowed"},
		{Postgres, "CREATE TABLE allowed (LIKE allowed INCLUDING ALL)"},
		{Postgres, "CREATE VIEW allowed_view AS SELECT * FROM allowed"},
		{Postgres, "ALTER VIEW allowed_view RENAME TO allowed"},
		{Postgres, `SELECT * FROM "allowed"`},
		{Postgres, "SELECT * FROM unnest(ARRAY[1])"},
		{Postgres, "INSERT INTO allowed (a) VALUES (1) ON CONFLICT (a) DO UPDATE SET a = 2"},
		{Postgres, "WITH RECURSIVE c AS (SELECT 1 UNION ALL SELECT * FROM c) SELECT * FROM c"},
		{SQLite, "SELECT * FROM [allowed]"},
		{SQLite, "SELECT * FROM `allowed`"},
	}
	for _, tc := range allowed {
		c := mustChecker(t, tc.d, Policy{AllowTables: []string{"allowed", "allowed_view", "allowed_mv"}})
		if _, err := c.Inspect(tc.sql); err != nil {
			t.Errorf("%s: expected allowed, got %v: %s", tc.d, err, tc.sql)
		}
	}

	rejected := []struct {
		d   Dialect
		sql string
	}{
		{MySQL, "SELECT * FROM secret"},
		{MySQL, "SELECT * FROM allowed JOIN secret ON 1=1"},
		{MySQL, "SELECT * FROM allowed, secret"},
		{MySQL, "SELECT * FROM (SELECT * FROM secret) x"},
		{MySQL, "SELECT * FROM allowed WHERE id IN (SELECT id FROM secret)"},
		{MySQL, "SELECT * FROM db.secret"},
		{MySQL, "UPDATE secret SET x = 1"},
		{MySQL, "UPDATE allowed, secret SET x = 1"},
		{MySQL, "INSERT INTO secret VALUES (1)"},
		{MySQL, "INSERT secret VALUES (1)"},
		{MySQL, "REPLACE INTO secret VALUES (1)"},
		{MySQL, "DELETE FROM secret"},
		{MySQL, "DROP TABLE allowed, secret"},
		{MySQL, "TRUNCATE TABLE secret"},
		{MySQL, "TRUNCATE secret"},
		{MySQL, "CREATE TABLE t AS SELECT * FROM secret"},
		{MySQL, "CREATE TABLE secret (id INT)"},
		{MySQL, "CREATE INDEX idx ON secret (id)"},
		{MySQL, "DROP INDEX idx ON secret"},
		{MySQL, "ALTER TABLE secret RENAME TO x"},
		{MySQL, "ALTER TABLE allowed RENAME TO secret"},
		{MySQL, "RENAME TABLE allowed TO secret"},
		{MySQL, "CREATE TABLE allowed (id INT, FOREIGN KEY (id) REFERENCES secret(id))"},
		{MySQL, "CREATE VIEW secret_view AS SELECT * FROM allowed"},
		{MySQL, "DROP VIEW secret_view"},
		{MySQL, "CREATE TABLE allowed LIKE secret"},
		{MySQL, "CREATE TABLE allowed (LIKE secret)"},
		{MySQL, "CREATE SEQUENCE seq"},
		{MySQL, "WITH secret AS (SELECT 1) INSERT INTO secret VALUES (1)"},
		{MySQL, "WITH secret AS (SELECT 1) REPLACE INTO secret VALUES (1)"},
		{MySQL, "WITH secret AS (SELECT 1) UPDATE secret SET x = 1"},
		{MySQL, "WITH secret AS (SELECT 1) DELETE FROM secret"},
		{Postgres, "CREATE MATERIALIZED VIEW secret_mv AS SELECT * FROM allowed"},
		{Postgres, "DROP MATERIALIZED VIEW secret_mv"},
		{Postgres, "REFRESH MATERIALIZED VIEW secret_mv"},
		{Postgres, "CREATE TRIGGER tr AFTER INSERT ON secret FOR EACH ROW EXECUTE FUNCTION f()"},
		{Postgres, "DROP TRIGGER tr ON secret"},
		{Postgres, "ALTER VIEW allowed_view RENAME TO secret"},
		{Postgres, "CREATE TABLE allowed (LIKE secret INCLUDING ALL)"},
		{Postgres, "WITH secret AS (SELECT 1) INSERT INTO secret VALUES (1)"},
		{Postgres, "WITH secret AS (SELECT 1) UPDATE secret SET id = 2"},
		{Postgres, "WITH secret AS (SELECT 1) DELETE FROM secret"},
		{SQLite, "WITH secret AS (SELECT 1) DELETE FROM secret"},
		{MySQL, "SELECT * FROM allowed, LATERAL (SELECT * FROM secret) x"},
		{MySQL, "SELECT * FROM secret WHERE id IN (WITH secret AS (SELECT 1) SELECT * FROM secret)"},
		{MySQL, "WITH secret AS (SELECT * FROM secret) SELECT * FROM secret"},
		{MySQL, "WITH a AS (SELECT * FROM b), b AS (SELECT * FROM allowed) SELECT * FROM a"},
		{MySQL, "SHOW CREATE TABLE secret"},
		{MySQL, "SHOW COLUMNS FROM secret"},
		{MySQL, "DESCRIBE secret"},
		{MySQL, "EXPLAIN secret"},
		{MySQL, "EXPLAIN SELECT * FROM secret"},
		{MySQL, "HANDLER secret OPEN"},
		{MySQL, "SELECT * FROM `secret`"},
		{Postgres, `SELECT * FROM "secret"`},
		{Postgres, `WITH "Secret" AS (SELECT 1) SELECT * FROM secret`},
		{Postgres, "DELETE FROM allowed USING secret WHERE allowed.id = secret.id"},
		{Postgres, "MERGE INTO allowed USING secret ON allowed.id = secret.id WHEN MATCHED THEN DELETE"},
		{Postgres, "SELECT * FROM allowed WHERE id IN (SELECT id FROM secret) FOR UPDATE"},
		{SQLite, "SELECT * FROM [secret]"},
		{SQLite, "SELECT * FROM `secret`"},
		{SQLite, "UPDATE ONLY secret SET x = 1"},
		{SQLite, "WITH c AS (SELECT * FROM allowed) SELECT * FROM c UNION SELECT * FROM secret"},
	}
	for _, tc := range rejected {
		c := mustChecker(t, tc.d, Policy{AllowTables: []string{"allowed"}})
		if _, err := c.Inspect(tc.sql); err == nil {
			t.Errorf("%s: expected rejection: %s", tc.d, tc.sql)
		}
	}
}

func TestUnknownDDLFailsClosedOnlyWithAllowlist(t *testing.T) {
	if _, err := mustChecker(t, Postgres, Policy{AllowTables: []string{"allowed"}}).Inspect("CREATE SEQUENCE seq"); err == nil {
		t.Error("unknown DDL must be rejected when an allowlist is configured")
	}
	if _, err := mustChecker(t, Postgres, Policy{}).Inspect("CREATE SEQUENCE seq"); err != nil {
		t.Errorf("unknown DDL without an allowlist should be allowed: %v", err)
	}
}

func TestCTEScopeIsPrecise(t *testing.T) {
	c := mustChecker(t, Postgres, Policy{AllowTables: []string{"allowed"}})
	if _, err := c.Inspect(`WITH "Secret" AS (SELECT 1) SELECT * FROM "Secret"`); err != nil {
		t.Errorf("quoted CTE reference should match: %v", err)
	}
}

func TestDatabaseAllowlist(t *testing.T) {
	allowed := []struct {
		d   Dialect
		p   Policy
		sql string
	}{
		{MySQL, Policy{Database: "db1", AllowDatabases: []string{"db1"}}, "SELECT * FROM db1.t"},
		{MySQL, Policy{Database: "db1", AllowDatabases: []string{"db1"}}, "SELECT * FROM t"},
		{MySQL, Policy{Database: "db1", AllowDatabases: []string{"db1"}}, "SHOW TABLES FROM db1"},
		{MySQL, Policy{Database: "db1", AllowDatabases: []string{"db1"}}, "SHOW TABLES"},
		{MySQL, Policy{Database: "db1", AllowDatabases: []string{"db1"}}, "SHOW COLUMNS FROM db1.t"},
		{MySQL, Policy{Database: "db1", AllowDatabases: []string{"db1"}}, "USE db1"},
		{MySQL, Policy{Database: "db1", AllowDatabases: []string{"db1"}}, "CREATE DATABASE db1"},
		{MySQL, Policy{Database: "db1", AllowDatabases: []string{"db1"}, AllowTables: []string{"db1.t"}}, "SELECT * FROM db1.t"},
		{MySQL, Policy{Database: "db1", AllowDatabases: []string{"db1"}, AllowTables: []string{"db1.t"}}, "SELECT * FROM t"},
		{Postgres, Policy{Database: "public", AllowDatabases: []string{"public"}}, "SELECT * FROM public.t"},
	}
	for _, tc := range allowed {
		c := mustChecker(t, tc.d, tc.p)
		if _, err := c.Inspect(tc.sql); err != nil {
			t.Errorf("%s: expected allowed, got %v: %s", tc.d, err, tc.sql)
		}
	}

	rejected := []struct {
		d   Dialect
		p   Policy
		sql string
	}{
		{MySQL, Policy{Database: "db1", AllowDatabases: []string{"db1"}}, "SELECT * FROM db2.t"},
		{MySQL, Policy{AllowDatabases: []string{"db1"}}, "SELECT * FROM t"},
		{MySQL, Policy{Database: "db1", AllowDatabases: []string{"db1"}}, "SHOW TABLES FROM db2"},
		{MySQL, Policy{AllowDatabases: []string{"db1"}}, "SHOW TABLES"},
		{MySQL, Policy{Database: "db1", AllowDatabases: []string{"db1"}}, "SHOW COLUMNS FROM db2.t"},
		{MySQL, Policy{Database: "db1", AllowDatabases: []string{"db1"}}, "SHOW TRIGGERS FROM db2"},
		{MySQL, Policy{Database: "db1", AllowDatabases: []string{"db1"}}, "USE db2"},
		{MySQL, Policy{Database: "db1", AllowDatabases: []string{"db1"}}, "CREATE DATABASE db2"},
		{MySQL, Policy{Database: "db1", AllowDatabases: []string{"db1"}, AllowTables: []string{"db1.t"}}, "SELECT * FROM db2.t"},
		{MySQL, Policy{AllowDatabases: []string{"db1"}, AllowTables: []string{"db1.t"}}, "SELECT * FROM t"},
		{MySQL, Policy{AllowDatabases: []string{"db1"}}, "SELECT * FROM db2.t"},
		{SQLite, Policy{Database: "main", AllowDatabases: []string{"main"}}, "SELECT * FROM other.t"},
	}
	for _, tc := range rejected {
		c := mustChecker(t, tc.d, tc.p)
		if _, err := c.Inspect(tc.sql); err == nil {
			t.Errorf("%s: expected rejection: %s", tc.d, tc.sql)
		}
	}
}

func TestQueryClassification(t *testing.T) {
	cases := []struct {
		d     Dialect
		sql   string
		query bool
	}{
		{MySQL, "SELECT 1", true},
		{MySQL, "SHOW TABLES", true},
		{MySQL, "DESCRIBE t", true},
		{MySQL, "DESC t", true},
		{MySQL, "EXPLAIN SELECT 1", true},
		{MySQL, "WITH c AS (SELECT 1) SELECT * FROM c", true},
		{MySQL, "INSERT INTO t VALUES (1)", false},
		{MySQL, "UPDATE t SET a = 1", false},
		{MySQL, "DELETE FROM t", false},
		{MySQL, "CREATE TABLE t (id INT)", false},
		{MySQL, "DROP TABLE t", false},
		{Postgres, "INSERT INTO t (a) VALUES (1) RETURNING id", true},
		{Postgres, "UPDATE t SET a = 1 RETURNING *", true},
		{Postgres, "DELETE FROM t RETURNING id", true},
		{Postgres, "WITH c AS (SELECT 1) INSERT INTO t SELECT * FROM c RETURNING id", true},
		{Postgres, "WITH c AS (SELECT 1) INSERT INTO t SELECT * FROM c", false},
		{Postgres, "VALUES (1)", true},
		{Postgres, "TABLE t", true},
		{SQLite, "INSERT INTO t (a) VALUES (1) RETURNING id", true},
	}
	for _, tc := range cases {
		c := mustChecker(t, tc.d, Policy{})
		res, err := c.Inspect(tc.sql)
		if err != nil {
			t.Errorf("%s: unexpected error %v: %s", tc.d, err, tc.sql)
			continue
		}
		if res.Query != tc.query {
			t.Errorf("%s: Query=%v want %v: %s", tc.d, res.Query, tc.query, tc.sql)
		}
	}
}

func TestNewCheckerValidation(t *testing.T) {
	bad := []struct {
		name string
		d    Dialect
		p    Policy
	}{
		{"dialect", "oracle", Policy{}},
		{"empty db entry", MySQL, Policy{AllowDatabases: []string{" "}}},
		{"qualified db entry", MySQL, Policy{AllowDatabases: []string{"db.t"}}},
		{"default db not allowed", MySQL, Policy{Database: "db2", AllowDatabases: []string{"db1"}}},
		{"empty table entry", MySQL, Policy{AllowTables: []string{""}}},
		{"too many table parts", MySQL, Policy{AllowTables: []string{"a.b.c"}}},
		{"empty table schema", MySQL, Policy{AllowTables: []string{".t"}}},
		{"empty table name", MySQL, Policy{AllowTables: []string{"db."}}},
	}
	for _, tc := range bad {
		if _, err := NewChecker(tc.d, tc.p); err == nil {
			t.Errorf("%s: expected error", tc.name)
		}
	}
}
