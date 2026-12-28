package redact

import (
	"strings"
	"testing"
)

func TestBuildRedactsMysqlSecrets(t *testing.T) {
	dsn := "alice:s3cr3t@tcp(db.internal:3306)/appdb"
	r := Build("mysql", dsn, "appdb")
	msg := "dial tcp db.internal:3306 failed for host db.internal user alice using s3cr3t dsn=" + dsn + " db=appdb"
	out := r.String(msg)
	for _, leak := range []string{"s3cr3t", "alice", "db.internal", "appdb", dsn} {
		if strings.Contains(out, leak) {
			t.Errorf("output leaked %q: %s", leak, out)
		}
	}
}

func TestBuildRedactsPostgresSecrets(t *testing.T) {
	dsn := "postgres://alice:s3cr3t@pg.internal:5432/prod"
	r := Build("postgresql", dsn, "public")
	msg := "connection to pg.internal:5432 failed: password authentication failed for user alice (password s3cr3t, db prod)"
	out := r.String(msg)
	for _, leak := range []string{"s3cr3t", "alice", "pg.internal", "prod", "5432"} {
		if strings.Contains(out, leak) {
			t.Errorf("output leaked %q: %s", leak, out)
		}
	}
}

func TestBuildRedactsSQLitePath(t *testing.T) {
	dsn := "file:/tmp/secretdir/app.db?mode=ro"
	r := Build("sqlite", dsn, "main")
	msg := "unable to open database file /tmp/secretdir/app.db (dsn " + dsn + ")"
	out := r.String(msg)
	for _, leak := range []string{"/tmp/secretdir/app.db", dsn} {
		if strings.Contains(out, leak) {
			t.Errorf("output leaked %q: %s", leak, out)
		}
	}
}
