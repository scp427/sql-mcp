package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sql-mcp/internal/config"
	"sql-mcp/internal/dbexec"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func runJSON(t *testing.T, out string) []map[string]any {
	t.Helper()
	if strings.TrimSpace(out) == "" {
		return nil
	}
	var responses []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var resp map[string]any
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("invalid output line %q: %v", line, err)
		}
		responses = append(responses, resp)
	}
	return responses
}

func findResponse(t *testing.T, responses []map[string]any, id string) map[string]any {
	t.Helper()
	for _, resp := range responses {
		if resp["id"] == id {
			return resp
		}
	}
	t.Fatalf("no response for id %q in %v", id, responses)
	return nil
}

func toolContent(t *testing.T, resp map[string]any) (string, bool) {
	t.Helper()
	result, ok := resp["result"].(map[string]any)
	if !ok {
		t.Fatalf("response has no result: %v", resp)
	}
	content, ok := result["content"].([]any)
	if !ok || len(content) != 1 {
		t.Fatalf("content = %#v", result["content"])
	}
	item, ok := content[0].(map[string]any)
	if !ok || item["type"] != "text" {
		t.Fatalf("content item = %#v", content[0])
	}
	text, ok := item["text"].(string)
	if !ok {
		t.Fatalf("content text = %#v", item["text"])
	}
	isErr, _ := result["isError"].(bool)
	return text, isErr
}

func TestRunVersionAndUsage(t *testing.T) {
	var out, errBuf bytes.Buffer
	if err := run([]string{"--version"}, strings.NewReader(""), &out, &errBuf); err != nil {
		t.Fatalf("run --version: %v", err)
	}
	if out.String() != "sql-mcp 0.1.0\n" {
		t.Fatalf("version output = %q", out.String())
	}
	if errBuf.Len() != 0 {
		t.Fatalf("version stderr = %q", errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if err := run([]string{"extra"}, strings.NewReader(""), &out, &errBuf); err == nil || !strings.Contains(err.Error(), "unexpected arguments") {
		t.Fatalf("unexpected args error = %v", err)
	}
}

func TestRunRequiresConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SQL_MCP_CONFIG", "")
	var out, errBuf bytes.Buffer
	err := run(nil, strings.NewReader(""), &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), filepath.Join(home, ".config", "sql-mcp", "config.yaml")) {
		t.Fatalf("run error = %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("stdout = %q", out.String())
	}
}

func TestRunEndToEndSQLite(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "app.db")
	cfgPath := filepath.Join(dir, "config.yaml")

	seed, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open seed db: %v", err)
	}
	for _, stmt := range []string{
		`CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT)`,
		`INSERT INTO items (id, name) VALUES (1, 'alpha')`,
	} {
		if _, err := seed.Exec(stmt); err != nil {
			seed.Close()
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("close seed: %v", err)
	}

	writeFile(t, cfgPath, fmt.Sprintf(`datasources:
  - name: local
    driver: sqlite
    dsn: %q
    readonly: true
    allow_tables: [items]
    timeout_seconds: 5
`, dbPath))

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":"init","method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":"q","method":"tools/call","params":{"name":"execute_sql","arguments":{"sql":"SELECT id, name FROM items ORDER BY id"}}}`,
		`{"jsonrpc":"2.0","id":"bad","method":"tools/call","params":{"name":"execute_sql","arguments":{"sql":"DELETE FROM items"}}}`,
	}, "\n") + "\n"

	var stdout, stderr bytes.Buffer
	if err := run([]string{"--config", cfgPath}, strings.NewReader(input), &stdout, &stderr); err != nil {
		t.Fatalf("run: %v", err)
	}
	responses := runJSON(t, stdout.String())
	if len(responses) != 3 {
		t.Fatalf("responses = %v", responses)
	}
	initResp := findResponse(t, responses, "init")
	if initResp["result"].(map[string]any)["protocolVersion"] != "2025-03-26" {
		t.Fatalf("init response = %v", initResp)
	}

	text, isErr := toolContent(t, findResponse(t, responses, "q"))
	if isErr {
		t.Fatalf("query error: %s", text)
	}
	var qr struct {
		Columns  []string `json:"columns"`
		Rows     [][]any  `json:"rows"`
		RowCount int      `json:"row_count"`
	}
	if err := json.Unmarshal([]byte(text), &qr); err != nil {
		t.Fatalf("query payload: %v (%s)", err, text)
	}
	if strings.Join(qr.Columns, ",") != "id,name" || qr.RowCount != 1 || len(qr.Rows) != 1 || qr.Rows[0][1] != "alpha" {
		t.Fatalf("query result = %#v", qr)
	}

	text, isErr = toolContent(t, findResponse(t, responses, "bad"))
	if !isErr || !strings.Contains(text, "read-only") {
		t.Fatalf("delete text=%q isError=%v", text, isErr)
	}
	if strings.Contains(stdout.String(), dbPath) || strings.Contains(stdout.String(), "sqlite") {
		t.Fatalf("stdout leaks connection details: %s", stdout.String())
	}
	if !strings.Contains(stderr.String(), "serving 1 datasource(s)") {
		t.Fatalf("stderr = %q", stderr.String())
	}

	// The environment variable is used when --config is absent.
	t.Setenv("SQL_MCP_CONFIG", cfgPath)
	var envOut, envErr bytes.Buffer
	if err := run(nil, strings.NewReader(`{"jsonrpc":"2.0","id":"p","method":"ping"}`+"\n"), &envOut, &envErr); err != nil {
		t.Fatalf("run with env config: %v", err)
	}
	envResponses := runJSON(t, envOut.String())
	if len(envResponses) != 1 || envResponses[0]["id"] != "p" {
		t.Fatalf("env responses = %v", envResponses)
	}
	if result, ok := envResponses[0]["result"].(map[string]any); !ok || len(result) != 0 {
		t.Fatalf("env ping result = %v", envResponses[0])
	}
}

func TestDefaultConfigPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SQL_MCP_CONFIG", "")
	dir := filepath.Join(home, ".config", "sql-mcp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir default config dir: %v", err)
	}
	dbPath := filepath.Join(home, "default.db")
	cfgPath := filepath.Join(dir, "config.yaml")
	writeFile(t, cfgPath, fmt.Sprintf(`datasources:
  - name: local
    driver: sqlite
    dsn: %q
    readonly: true
`, dbPath))

	input := `{"jsonrpc":"2.0","id":"p","method":"ping"}` + "\n"
	var stdout, stderr bytes.Buffer
	if err := run(nil, strings.NewReader(input), &stdout, &stderr); err != nil {
		t.Fatalf("run with default config: %v", err)
	}
	responses := runJSON(t, stdout.String())
	if len(responses) != 1 || responses[0]["id"] != "p" {
		t.Fatalf("responses = %v", responses)
	}
	if !strings.Contains(stderr.String(), "serving 1 datasource(s) over stdio") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

func TestRunInvalidTransport(t *testing.T) {
	var out, errBuf bytes.Buffer
	err := run([]string{"--transport", "sse"}, strings.NewReader(""), &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "unsupported transport") {
		t.Fatalf("run error = %v", err)
	}
}

func seedSQLiteConfig(t *testing.T, readonly bool) (string, string) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "app.db")
	cfgPath := filepath.Join(dir, "config.yaml")
	seed, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open seed db: %v", err)
	}
	for _, stmt := range []string{
		`CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT)`,
		`INSERT INTO items (id, name) VALUES (1, 'alpha'), (2, 'beta')`,
	} {
		if _, err := seed.Exec(stmt); err != nil {
			seed.Close()
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("close seed: %v", err)
	}
	writeFile(t, cfgPath, fmt.Sprintf(`datasources:
  - name: local
    driver: sqlite
    dsn: %q
    readonly: %t
    allow_tables: [items]
    timeout_seconds: 5
`, dbPath, readonly))
	return dbPath, cfgPath
}

func TestRunExecCLI(t *testing.T) {
	_, cfgPath := seedSQLiteConfig(t, true)

	var stdout, stderr bytes.Buffer
	if err := run([]string{"exec", "--config", cfgPath, "--max-rows", "1", "SELECT id, name FROM items ORDER BY id"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("exec query: %v (stderr=%s)", err, stderr.String())
	}
	var qr dbexec.QueryResult
	if err := json.Unmarshal(stdout.Bytes(), &qr); err != nil {
		t.Fatalf("exec output is not query JSON: %v\n%s", err, stdout.String())
	}
	if strings.Join(qr.Columns, ",") != "id,name" || qr.RowCount != 1 || !qr.Truncated || qr.Rows[0][1] != "alpha" {
		t.Fatalf("query result = %#v", qr)
	}

	stdout.Reset()
	if err := run([]string{"--config", cfgPath, "exec", "DELETE FROM items"}, strings.NewReader(""), &stdout, &stderr); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("read-only exec error = %v", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("read-only stdout = %q", stdout.String())
	}

	if err := run([]string{"exec", "--config", cfgPath}, strings.NewReader(""), &stdout, &stderr); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Fatalf("missing SQL error = %v", err)
	}
	if err := run([]string{"exec", "--config", cfgPath, "--max-rows", "0", "SELECT 1"}, strings.NewReader(""), &stdout, &stderr); err == nil || !strings.Contains(err.Error(), "max-rows") {
		t.Fatalf("invalid max-rows error = %v", err)
	}
}

func TestRunExecCLIWrite(t *testing.T) {
	_, cfgPath := seedSQLiteConfig(t, false)
	var stdout, stderr bytes.Buffer
	if err := run([]string{"exec", "--config", cfgPath, "INSERT INTO items (name) VALUES ('gamma')"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("exec insert: %v", err)
	}
	var er dbexec.ExecResult
	if err := json.Unmarshal(stdout.Bytes(), &er); err != nil {
		t.Fatalf("exec output is not exec JSON: %v\n%s", err, stdout.String())
	}
	if er.RowsAffected != 1 {
		t.Fatalf("rows_affected = %d", er.RowsAffected)
	}
}

func TestServeHTTPWithSQLite(t *testing.T) {
	_, cfgPath := seedSQLiteConfig(t, true)
	cfg, err := config.LoadFile(cfgPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	manager, err := dbexec.Open(cfg)
	if err != nil {
		t.Fatalf("open manager: %v", err)
	}
	defer manager.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveHTTP(ctx, ln, manager) }()

	url := "http://" + ln.Addr().String() + "/mcp"
	post := func(body string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", url, err)
		}
		defer resp.Body.Close()
		payload, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		return resp.StatusCode, string(payload)
	}

	status, body := post(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	if status != http.StatusOK || !strings.Contains(body, `"protocolVersion":"2025-06-18"`) {
		t.Fatalf("initialize status=%d body=%s", status, body)
	}
	status, body = post(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"execute_sql","arguments":{"sql":"SELECT id, name FROM items ORDER BY id"}}}`)
	if status != http.StatusOK || !strings.Contains(body, `alpha`) || !strings.Contains(body, `beta`) {
		t.Fatalf("query status=%d body=%s", status, body)
	}
	status, body = post(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"execute_sql","arguments":{"sql":"DELETE FROM items"}}}`)
	if status != http.StatusOK || !strings.Contains(body, `isError":true`) || !strings.Contains(body, `read-only`) {
		t.Fatalf("delete status=%d body=%s", status, body)
	}
	status, body = post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if status != http.StatusAccepted || body != "" {
		t.Fatalf("notification status=%d body=%q", status, body)
	}
	badHostReq, err := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"jsonrpc":"2.0","id":4,"method":"ping"}`))
	if err != nil {
		t.Fatalf("new bad-host request: %v", err)
	}
	badHostReq.Host = "evil.example"
	badHostReq.Header.Set("Content-Type", "application/json")
	badHostResp, err := http.DefaultClient.Do(badHostReq)
	if err != nil {
		t.Fatalf("bad-host POST: %v", err)
	}
	badHostResp.Body.Close()
	if badHostResp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad-host status = %d, want 403", badHostResp.StatusCode)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serveHTTP: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("serveHTTP did not stop after context cancellation")
	}
}

func TestRunInvalidConfigDoesNotLeakSecret(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "bad.yaml")
	writeFile(t, cfgPath, "datasources:\n  - name: bad\n    driver: mysql\n    dsn: \"user:secretpw@tcp(\"\n")

	var out, errBuf bytes.Buffer
	err := run([]string{"--config", cfgPath}, strings.NewReader(""), &out, &errBuf)
	if err == nil {
		t.Fatalf("run succeeded on invalid DSN")
	}
	if !strings.Contains(err.Error(), "invalid mysql dsn") {
		t.Fatalf("error = %v", err)
	}
	if strings.Contains(err.Error(), "secretpw") {
		t.Fatalf("error leaks password: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("stdout = %q", out.String())
	}
}
