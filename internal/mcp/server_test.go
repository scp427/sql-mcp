package mcp

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"sql-mcp/internal/config"
	"sql-mcp/internal/dbexec"
)

type fakeExecutor struct {
	names       []string
	readOnly    map[string]bool
	defaultName string
	secret      string
	calls       []fakeCall
	execute     func(ctx context.Context, sourceName, sqlText string, maxRows int) (any, error)
}

type fakeCall struct {
	datasource string
	sql        string
	maxRows    int
}

func (f *fakeExecutor) Names() []string { return f.names }

func (f *fakeExecutor) IsReadOnly(name string) bool { return f.readOnly[name] }

func (f *fakeExecutor) DefaultName() string { return f.defaultName }

func (f *fakeExecutor) Execute(ctx context.Context, sourceName, sqlText string, maxRows int) (any, error) {
	f.calls = append(f.calls, fakeCall{datasource: sourceName, sql: sqlText, maxRows: maxRows})
	if f.execute != nil {
		return f.execute(ctx, sourceName, sqlText, maxRows)
	}
	return map[string]any{"ok": true}, nil
}

func parseResponses(t *testing.T, out string) []map[string]any {
	t.Helper()
	if strings.TrimSpace(out) == "" {
		return nil
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	responses := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var resp map[string]any
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("response line is not JSON: %v\nline: %s", err, line)
		}
		responses = append(responses, resp)
	}
	return responses
}

func runServer(t *testing.T, ex Executor, input string) ([]map[string]any, error) {
	t.Helper()
	var out bytes.Buffer
	srv := NewServer(ex)
	err := srv.Serve(context.Background(), strings.NewReader(input), &out)
	return parseResponses(t, out.String()), err
}

func mustRun(t *testing.T, ex Executor, lines ...string) []map[string]any {
	t.Helper()
	responses, err := runServer(t, ex, strings.Join(lines, "\n")+"\n")
	if err != nil {
		t.Fatalf("Serve: %v", err)
	}
	return responses
}

func responseByID(t *testing.T, responses []map[string]any, id string) map[string]any {
	t.Helper()
	for _, resp := range responses {
		if got, ok := resp["id"].(string); ok && got == id {
			return resp
		}
	}
	t.Fatalf("no response with id %q in %v", id, responses)
	return nil
}

func responseResult(t *testing.T, resp map[string]any) map[string]any {
	t.Helper()
	result, ok := resp["result"].(map[string]any)
	if !ok {
		t.Fatalf("response has no result object: %v", resp)
	}
	return result
}

func responseError(t *testing.T, resp map[string]any) (float64, string) {
	t.Helper()
	errObj, ok := resp["error"].(map[string]any)
	if !ok {
		t.Fatalf("response has no error object: %v", resp)
	}
	code, ok := errObj["code"].(float64)
	if !ok {
		t.Fatalf("error code is not a number: %v", errObj)
	}
	msg, _ := errObj["message"].(string)
	return code, msg
}

func toolText(t *testing.T, resp map[string]any) (string, bool) {
	t.Helper()
	result := responseResult(t, resp)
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
		t.Fatalf("content text is not a string: %#v", item["text"])
	}
	isErr, _ := result["isError"].(bool)
	return text, isErr
}

func TestInitializePingAndToolsList(t *testing.T) {
	fake := &fakeExecutor{
		names:       []string{"local"},
		readOnly:    map[string]bool{"local": true},
		defaultName: "local",
		secret:      "hunter2-dsn",
	}
	responses := mustRun(t, fake,
		`{"jsonrpc":"2.0","id":"init1","method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":"init2","method":"initialize","params":{"protocolVersion":"1999-01-01"}}`,
		`{"jsonrpc":"2.0","id":"ping1","method":"ping"}`,
		`{"jsonrpc":"2.0","id":"tools1","method":"tools/list"}`,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"init1"}}`,
	)
	if len(responses) != 4 {
		t.Fatalf("got %d responses, want 4: %v", len(responses), responses)
	}

	init1 := responseResult(t, responseByID(t, responses, "init1"))
	if init1["protocolVersion"] != "2025-03-26" {
		t.Fatalf("protocolVersion = %v", init1["protocolVersion"])
	}
	serverInfo, ok := init1["serverInfo"].(map[string]any)
	if !ok || serverInfo["name"] != "sql-mcp" || serverInfo["version"] == "" {
		t.Fatalf("serverInfo = %#v", init1["serverInfo"])
	}
	caps, ok := init1["capabilities"].(map[string]any)
	if !ok {
		t.Fatalf("capabilities = %#v", init1["capabilities"])
	}
	toolsCap, ok := caps["tools"].(map[string]any)
	if !ok || toolsCap["listChanged"] != false {
		t.Fatalf("tools capability = %#v", caps["tools"])
	}

	init2 := responseResult(t, responseByID(t, responses, "init2"))
	if init2["protocolVersion"] != supportedProtocolVersions[0] {
		t.Fatalf("fallback protocolVersion = %v", init2["protocolVersion"])
	}

	ping := responseResult(t, responseByID(t, responses, "ping1"))
	if len(ping) != 0 {
		t.Fatalf("ping result = %#v, want empty", ping)
	}

	toolsResult := responseResult(t, responseByID(t, responses, "tools1"))
	tools, ok := toolsResult["tools"].([]any)
	if !ok || len(tools) != 2 {
		t.Fatalf("tools = %#v", toolsResult["tools"])
	}
	byName := map[string]map[string]any{}
	for _, raw := range tools {
		tool, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("tool = %#v", raw)
		}
		name, _ := tool["name"].(string)
		byName[name] = tool
	}
	execTool, ok := byName["execute_sql"]
	if !ok {
		t.Fatalf("execute_sql missing from %v", byName)
	}
	schema, ok := execTool["inputSchema"].(map[string]any)
	if !ok {
		t.Fatalf("execute_sql inputSchema = %#v", execTool["inputSchema"])
	}
	if schema["type"] != "object" || schema["additionalProperties"] != false {
		t.Fatalf("execute_sql schema = %#v", schema)
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("execute_sql properties = %#v", schema["properties"])
	}
	for _, field := range []string{"sql", "datasource", "max_rows"} {
		if _, ok := props[field]; !ok {
			t.Fatalf("execute_sql properties missing %q: %v", field, props)
		}
	}
	maxRows, ok := props["max_rows"].(map[string]any)
	if !ok || maxRows["minimum"] != float64(1) || maxRows["maximum"] != float64(dbexec.MaxRowsLimit) || maxRows["default"] != float64(dbexec.DefaultMaxRows) {
		t.Fatalf("max_rows schema = %#v", props["max_rows"])
	}
	required, ok := schema["required"].([]any)
	if !ok || len(required) != 1 || required[0] != "sql" {
		t.Fatalf("execute_sql required = %#v", schema["required"])
	}
	if _, ok := byName["list_datasources"]; !ok {
		t.Fatalf("list_datasources missing from %v", byName)
	}
	if strings.Contains(fmt.Sprint(responses), fake.secret) {
		t.Fatalf("tool metadata leaked executor secret")
	}
}

func TestListDatasourcesAndToolArgumentHandling(t *testing.T) {
	fake := &fakeExecutor{
		names:       []string{"analytics", "local"},
		readOnly:    map[string]bool{"analytics": false, "local": true},
		defaultName: "local",
		secret:      "hunter2-dsn",
		execute: func(_ context.Context, sourceName, sqlText string, maxRows int) (any, error) {
			return map[string]any{"source": sourceName, "sql": sqlText, "max_rows": maxRows}, nil
		},
	}
	responses := mustRun(t, fake,
		`{"jsonrpc":"2.0","id":"list1","method":"tools/call","params":{"name":"list_datasources"}}`,
		`{"jsonrpc":"2.0","id":"list2","method":"tools/call","params":{"name":"list_datasources","arguments":{"extra":true}}}`,
		`{"jsonrpc":"2.0","id":"exec1","method":"tools/call","params":{"name":"execute_sql","arguments":{"sql":"SELECT 1","datasource":"local","max_rows":7}}}`,
		`{"jsonrpc":"2.0","id":"exec2","method":"tools/call","params":{"name":"execute_sql","arguments":{"sql":"SELECT 1","max_rows":0}}}`,
		`{"jsonrpc":"2.0","id":"exec3","method":"tools/call","params":{"name":"execute_sql","arguments":{"sql":"SELECT 1"}}}`,
		`{"jsonrpc":"2.0","id":"exec4","method":"tools/call","params":{"name":"execute_sql","arguments":{"sql":"SELECT 1","datasource":5}}}`,
		`{"jsonrpc":"2.0","id":"exec5","method":"tools/call","params":{"name":"execute_sql","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":"unknown1","method":"tools/call","params":{"name":"drop_everything"}}`,
		`{"jsonrpc":"2.0","id":"method1","method":"resources/list"}`,
		`{"jsonrpc":"2.0","id":"bad1","method":"tools/call","params":{"args":{}}}`,
	)

	text, isErr := toolText(t, responseByID(t, responses, "list1"))
	if isErr {
		t.Fatalf("list_datasources returned error: %s", text)
	}
	var listed struct {
		Datasources []datasourceInfo `json:"datasources"`
		Default     string           `json:"default"`
	}
	if err := json.Unmarshal([]byte(text), &listed); err != nil {
		t.Fatalf("list payload: %v (%s)", err, text)
	}
	if len(listed.Datasources) != 2 || listed.Datasources[0].Name != "analytics" || listed.Datasources[0].ReadOnly ||
		listed.Datasources[1].Name != "local" || !listed.Datasources[1].ReadOnly {
		t.Fatalf("listed = %#v", listed)
	}
	if listed.Default != "local" {
		t.Fatalf("default = %q", listed.Default)
	}
	if strings.Contains(text, fake.secret) || strings.Contains(text, "dsn") {
		t.Fatalf("list output leaks config: %s", text)
	}

	text, isErr = toolText(t, responseByID(t, responses, "list2"))
	if !isErr || !strings.Contains(text, "unknown field") {
		t.Fatalf("list2 text=%q isError=%v", text, isErr)
	}

	text, isErr = toolText(t, responseByID(t, responses, "exec1"))
	if isErr {
		t.Fatalf("exec1 error: %s", text)
	}
	if !strings.Contains(text, `"max_rows":7`) {
		t.Fatalf("exec1 payload = %s", text)
	}

	text, isErr = toolText(t, responseByID(t, responses, "exec2"))
	if !isErr || !strings.Contains(text, "max_rows must be between 1 and 1000") {
		t.Fatalf("exec2 text=%q isError=%v", text, isErr)
	}

	text, isErr = toolText(t, responseByID(t, responses, "exec3"))
	if isErr {
		t.Fatalf("exec3 error: %s", text)
	}

	text, isErr = toolText(t, responseByID(t, responses, "exec4"))
	if !isErr || !strings.Contains(text, "invalid arguments") {
		t.Fatalf("exec4 text=%q isError=%v", text, isErr)
	}
	text, isErr = toolText(t, responseByID(t, responses, "exec5"))
	if !isErr || !strings.Contains(text, "sql is required") {
		t.Fatalf("exec5 text=%q isError=%v", text, isErr)
	}

	code, msg := responseError(t, responseByID(t, responses, "unknown1"))
	if code != codeInvalidParams || !strings.Contains(msg, "unknown tool") {
		t.Fatalf("unknown tool error = %v %q", code, msg)
	}
	code, msg = responseError(t, responseByID(t, responses, "method1"))
	if code != codeMethodNotFound || msg != "method not found" {
		t.Fatalf("unknown method error = %v %q", code, msg)
	}
	code, _ = responseError(t, responseByID(t, responses, "bad1"))
	if code != codeInvalidParams {
		t.Fatalf("missing tool name error code = %v", code)
	}
	wantCalls := []fakeCall{
		{datasource: "local", sql: "SELECT 1", maxRows: 7},
		{datasource: "", sql: "SELECT 1", maxRows: dbexec.DefaultMaxRows},
	}
	if len(fake.calls) != len(wantCalls) || fake.calls[0] != wantCalls[0] || fake.calls[1] != wantCalls[1] {
		t.Fatalf("final calls = %#v, want %#v", fake.calls, wantCalls)
	}
}

func TestSQLiteIntegration(t *testing.T) {
	path := t.TempDir() + "/mcp.db"
	seed, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open seed db: %v", err)
	}
	for _, stmt := range []string{
		`CREATE TABLE allowed (id INTEGER PRIMARY KEY, name TEXT)`,
		`CREATE TABLE secret (id INTEGER PRIMARY KEY, name TEXT)`,
		`INSERT INTO allowed (id, name) VALUES (1, 'alpha'), (2, 'beta')`,
		`INSERT INTO secret (id, name) VALUES (1, 'classified')`,
	} {
		if _, err := seed.Exec(stmt); err != nil {
			seed.Close()
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("close seed: %v", err)
	}

	mgr, err := dbexec.Open(&config.Config{
		Datasources: []config.Source{{
			Name:        "local",
			Driver:      "sqlite",
			DSN:         path,
			ReadOnly:    true,
			AllowTables: []string{"allowed"},
			Timeout:     5 * time.Second,
		}},
	})
	if err != nil {
		t.Fatalf("dbexec.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := mgr.Close(); err != nil {
			t.Errorf("manager Close: %v", err)
		}
	})

	responses := mustRun(t, mgr,
		`{"jsonrpc":"2.0","id":"q1","method":"tools/call","params":{"name":"execute_sql","arguments":{"sql":"SELECT id, name FROM allowed ORDER BY id","max_rows":10}}}`,
		`{"jsonrpc":"2.0","id":"q2","method":"tools/call","params":{"name":"execute_sql","arguments":{"sql":"INSERT INTO allowed (name) VALUES ('x')"}}}`,
		`{"jsonrpc":"2.0","id":"q3","method":"tools/call","params":{"name":"execute_sql","arguments":{"sql":"SELECT * FROM secret"}}}`,
		`{"jsonrpc":"2.0","id":"q4","method":"tools/call","params":{"name":"execute_sql","arguments":{"sql":"SELECT missing_column FROM allowed"}}}`,
		`{"jsonrpc":"2.0","id":"q5","method":"tools/call","params":{"name":"execute_sql","arguments":{"sql":"   "}}}`,
		`{"jsonrpc":"2.0","id":"q6","method":"tools/call","params":{"name":"execute_sql","arguments":{"sql":"SELECT 1","max_rows":5000}}}`,
		`{"jsonrpc":"2.0","id":"q7","method":"tools/call","params":{"name":"execute_sql","arguments":{"sql":"SELECT 1","datasource":"nope"}}}`,
		`{"jsonrpc":"2.0","id":"list1","method":"tools/call","params":{"name":"list_datasources","arguments":{}}}`,
	)

	text, isErr := toolText(t, responseByID(t, responses, "q1"))
	if isErr {
		t.Fatalf("q1 error: %s", text)
	}
	var qr dbexec.QueryResult
	if err := json.Unmarshal([]byte(text), &qr); err != nil {
		t.Fatalf("q1 payload: %v (%s)", err, text)
	}
	if strings.Join(qr.Columns, ",") != "id,name" || qr.RowCount != 2 || qr.Truncated || len(qr.Rows) != 2 {
		t.Fatalf("q1 result = %#v", qr)
	}
	if qr.Rows[0][0] != float64(1) || qr.Rows[0][1] != "alpha" || qr.Rows[1][1] != "beta" {
		t.Fatalf("q1 rows = %#v", qr.Rows)
	}

	text, isErr = toolText(t, responseByID(t, responses, "q2"))
	if !isErr || !strings.Contains(text, "SQL rejected") || !strings.Contains(text, "read-only") {
		t.Fatalf("q2 text=%q isError=%v", text, isErr)
	}
	text, isErr = toolText(t, responseByID(t, responses, "q3"))
	if !isErr || !strings.Contains(text, "allow_tables") {
		t.Fatalf("q3 text=%q isError=%v", text, isErr)
	}
	text, isErr = toolText(t, responseByID(t, responses, "q4"))
	if !isErr || !strings.Contains(text, "no such column") {
		t.Fatalf("q4 text=%q isError=%v", text, isErr)
	}
	if strings.Contains(text, path) {
		t.Fatalf("q4 leaks database path: %s", text)
	}
	text, isErr = toolText(t, responseByID(t, responses, "q5"))
	if !isErr || !strings.Contains(text, "sql is required") {
		t.Fatalf("q5 text=%q isError=%v", text, isErr)
	}
	text, isErr = toolText(t, responseByID(t, responses, "q6"))
	if !isErr || !strings.Contains(text, "max_rows must be between") {
		t.Fatalf("q6 text=%q isError=%v", text, isErr)
	}
	text, isErr = toolText(t, responseByID(t, responses, "q7"))
	if !isErr || !strings.Contains(text, "unknown datasource") {
		t.Fatalf("q7 text=%q isError=%v", text, isErr)
	}

	text, isErr = toolText(t, responseByID(t, responses, "list1"))
	if isErr {
		t.Fatalf("list1 error: %s", text)
	}
	var listed listDatasourcesResult
	if err := json.Unmarshal([]byte(text), &listed); err != nil {
		t.Fatalf("list1 payload: %v (%s)", err, text)
	}
	if len(listed.Datasources) != 1 || listed.Datasources[0] != (datasourceInfo{Name: "local", ReadOnly: true}) || listed.Default != "local" {
		t.Fatalf("listed = %#v", listed)
	}
	if strings.Contains(text, path) || strings.Contains(text, "sqlite") {
		t.Fatalf("list output leaks connection details: %s", text)
	}
}

func TestProtocolErrorsAndContinuation(t *testing.T) {
	fake := &fakeExecutor{names: []string{"local"}}
	input := strings.Join([]string{
		``,
		`not json`,
		`[{"jsonrpc":"2.0","id":"x","method":"ping"}]`,
		`{"jsonrpc":"1.0","id":"bad2","method":"ping"}`,
		`{"jsonrpc":"2.0","id":"ok","method":"ping"}`,
	}, "\r\n") + "\r\n"
	responses, err := runServer(t, fake, input)
	if err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if len(responses) != 4 {
		t.Fatalf("got %d responses, want 4: %v", len(responses), responses)
	}
	if code, _ := responseError(t, responses[0]); code != codeParseError {
		t.Fatalf("parse error code = %v", code)
	}
	if responses[0]["id"] != nil {
		t.Fatalf("parse error id = %#v, want null", responses[0]["id"])
	}
	if code, _ := responseError(t, responses[1]); code != codeInvalidRequest {
		t.Fatalf("array request code = %v", code)
	}
	code, _ := responseError(t, responseByID(t, responses, "bad2"))
	if code != codeInvalidRequest {
		t.Fatalf("bad jsonrpc code = %v", code)
	}
	if result := responseResult(t, responseByID(t, responses, "ok")); len(result) != 0 {
		t.Fatalf("ping after errors = %#v", result)
	}
}

func TestContentLengthFraming(t *testing.T) {
	fake := &fakeExecutor{names: []string{"local"}}
	body1 := `{"jsonrpc":"2.0","id":"cl1","method":"ping"}`
	body2 := `{"jsonrpc":"2.0","id":"cl2","method":"initialize","params":{"protocolVersion":"bogus"}}`
	input := fmt.Sprintf("Content-Length: %d\r\nContent-Type: application/vscode-jsonrpc; charset=utf-8\r\n\r\n%s", len(body1), body1) +
		fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(body2), body2)
	responses, err := runServer(t, fake, input)
	if err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if len(responses) != 2 {
		t.Fatalf("got %d responses, want 2: %v", len(responses), responses)
	}
	if result := responseResult(t, responseByID(t, responses, "cl1")); len(result) != 0 {
		t.Fatalf("cl1 result = %#v", result)
	}
	initResult := responseResult(t, responseByID(t, responses, "cl2"))
	if initResult["protocolVersion"] != supportedProtocolVersions[0] {
		t.Fatalf("cl2 protocolVersion = %v", initResult["protocolVersion"])
	}
}

func TestNotificationsAreSilent(t *testing.T) {
	fake := &fakeExecutor{names: []string{"local"}}
	responses := mustRun(t, fake,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"tools/call","params":{"name":"execute_sql","arguments":{"sql":"SELECT 1"}}}`,
	)
	if len(responses) != 0 {
		t.Fatalf("notifications produced responses: %v", responses)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("tools/call notification executed: %#v", fake.calls)
	}
}

func TestInvalidContentLengthReturnsError(t *testing.T) {
	var out bytes.Buffer
	err := NewServer(&fakeExecutor{}).Serve(context.Background(), strings.NewReader("Content-Length: nope\r\n\r\n"), &out)
	if err == nil || !strings.Contains(err.Error(), "invalid Content-Length") {
		t.Fatalf("Serve error = %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("output = %q", out.String())
	}
}

func TestServeReturnsWhenContextCanceled(t *testing.T) {
	reader, writer := io.Pipe()
	defer writer.Close()
	defer reader.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- NewServer(&fakeExecutor{}).Serve(ctx, reader, &bytes.Buffer{})
	}()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve returned %v after cancellation", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve blocked after context cancellation")
	}
}

func TestServePropagatesExecutorErrorsAsToolErrors(t *testing.T) {
	fake := &fakeExecutor{
		names: []string{"local"},
		execute: func(context.Context, string, string, int) (any, error) {
			return nil, errors.New("boom")
		},
	}
	responses := mustRun(t, fake,
		`{"jsonrpc":"2.0","id":"e1","method":"tools/call","params":{"name":"execute_sql","arguments":{"sql":"SELECT 1"}}}`,
	)
	text, isErr := toolText(t, responseByID(t, responses, "e1"))
	if !isErr || text != "boom" {
		t.Fatalf("e1 text=%q isError=%v", text, isErr)
	}
}
