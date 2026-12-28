package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newHTTPTestServer(t *testing.T, ex Executor) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(NewServer(ex).HTTPHandler())
	t.Cleanup(ts.Close)
	return ts
}

func postHTTP(t *testing.T, url, contentType, body string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp, string(payload)
}

func decodeHTTPResponse(t *testing.T, body string) map[string]any {
	t.Helper()
	var resp map[string]any
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("response is not JSON: %v\nbody: %s", err, body)
	}
	return resp
}

func TestHTTPHandlerInitializeAndTools(t *testing.T) {
	fake := &fakeExecutor{
		names:       []string{"local"},
		readOnly:    map[string]bool{"local": true},
		defaultName: "local",
		execute: func(_ context.Context, _, _ string, _ int) (any, error) {
			return map[string]any{"columns": []string{"n"}, "rows": [][]any{{1}}}, nil
		},
	}
	ts := newHTTPTestServer(t, fake)
	url := ts.URL + "/mcp"

	resp, body := postHTTP(t, url, "application/json", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initialize status = %d, body = %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("initialize content-type = %q", ct)
	}
	initResp := decodeHTTPResponse(t, body)
	if initResp["id"] != float64(1) {
		t.Fatalf("initialize id = %v", initResp["id"])
	}
	result := responseResult(t, initResp)
	if result["protocolVersion"] != "2025-03-26" {
		t.Fatalf("initialize result = %v", result)
	}

	resp, body = postHTTP(t, url, "application/json; charset=utf-8", `{"jsonrpc":"2.0","id":"list","method":"tools/list"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tools/list status = %d, body = %s", resp.StatusCode, body)
	}
	toolsResp := decodeHTTPResponse(t, body)
	tools, ok := responseResult(t, toolsResp)["tools"].([]any)
	if !ok || len(tools) != 2 {
		t.Fatalf("tools = %#v", responseResult(t, toolsResp)["tools"])
	}

	resp, body = postHTTP(t, url, "application/json", `{"jsonrpc":"2.0","id":"call","method":"tools/call","params":{"name":"execute_sql","arguments":{"sql":"SELECT 1 AS n"}}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tools/call status = %d, body = %s", resp.StatusCode, body)
	}
	callResp := decodeHTTPResponse(t, body)
	text, isErr := toolText(t, callResp)
	if isErr || !strings.Contains(text, `"n"`) {
		t.Fatalf("tool call text=%q isError=%v", text, isErr)
	}
	if len(fake.calls) != 1 || fake.calls[0].sql != "SELECT 1 AS n" || fake.calls[0].maxRows != 100 {
		t.Fatalf("executor calls = %#v", fake.calls)
	}
}

func sendHTTPRequest(t *testing.T, url, host, origin, body string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if host != "" {
		req.Host = host
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp, string(payload)
}

func TestHTTPHandlerRejectsUntrustedHostAndOrigin(t *testing.T) {
	fake := &fakeExecutor{names: []string{"local"}}
	ts := newHTTPTestServer(t, fake)
	url := ts.URL + "/mcp"
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`

	resp, body := sendHTTPRequest(t, url, "evil.example", "", ping)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-loopback Host status = %d, body = %s", resp.StatusCode, body)
	}
	resp, body = sendHTTPRequest(t, url, "", "http://evil.example", ping)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin Origin status = %d, body = %s", resp.StatusCode, body)
	}
	resp, body = sendHTTPRequest(t, url, "", "null", ping)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("null Origin status = %d, body = %s", resp.StatusCode, body)
	}
	resp, body = sendHTTPRequest(t, url, "", ts.URL, ping)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("same-origin Origin status = %d, body = %s", resp.StatusCode, body)
	}

	explicit := httptest.NewServer(NewServer(fake).HTTPHandlerWithOptions(HTTPOptions{AllowNonLoopbackHost: true}))
	t.Cleanup(explicit.Close)
	explicitURL := explicit.URL + "/mcp"
	resp, body = sendHTTPRequest(t, explicitURL, "sql.example.com", "https://sql.example.com", ping)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("explicit non-loopback same-origin status = %d, body = %s", resp.StatusCode, body)
	}
	resp, body = sendHTTPRequest(t, explicitURL, "sql.example.com", "https://evil.example", ping)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("explicit cross-origin status = %d, body = %s", resp.StatusCode, body)
	}
}

func TestHTTPHandlerNotificationsAndClientResponses(t *testing.T) {
	ts := newHTTPTestServer(t, &fakeExecutor{})
	url := ts.URL + "/mcp"
	for _, body := range []string{
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`,
		`{"jsonrpc":"2.0","id":2,"error":{"code":-1,"message":"client error"}}`,
	} {
		resp, got := postHTTP(t, url, "application/json", body)
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("status for %s = %d, body = %s", body, resp.StatusCode, got)
		}
		if got != "" {
			t.Fatalf("body for %s = %q, want empty", body, got)
		}
	}
}

func TestHTTPHandlerErrorsAndRouting(t *testing.T) {
	ts := newHTTPTestServer(t, &fakeExecutor{
		execute: func(context.Context, string, string, int) (any, error) {
			return nil, errors.New("database unavailable")
		},
	})
	url := ts.URL + "/mcp"

	resp, body := postHTTP(t, url, "application/json", `{"jsonrpc":"2.0","id":"bad","method":"tools/call","params":{"name":"execute_sql","arguments":{"sql":"SELECT 1"}}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tool error status = %d, body = %s", resp.StatusCode, body)
	}
	text, isErr := toolText(t, decodeHTTPResponse(t, body))
	if !isErr || !strings.Contains(text, "database unavailable") {
		t.Fatalf("tool error text=%q isError=%v", text, isErr)
	}

	resp, body = postHTTP(t, url, "application/json", `{not json`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid JSON status = %d, body = %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("parse error content-type = %q", ct)
	}
	if errObj, ok := decodeHTTPResponse(t, body)["error"].(map[string]any); !ok || errObj["code"] != float64(codeParseError) {
		t.Fatalf("parse error body = %s", body)
	}

	resp, body = postHTTP(t, url, "application/json", "  \n")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty body status = %d, body = %s", resp.StatusCode, body)
	}

	resp, body = postHTTP(t, url, "text/plain", `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("wrong content-type status = %d, body = %s", resp.StatusCode, body)
	}

	resp, body = postHTTP(t, url, "", `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("missing content-type status = %d, body = %s", resp.StatusCode, body)
	}

	resp, body = postHTTP(t, ts.URL+"/other", "application/json", `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown path status = %d, body = %s", resp.StatusCode, body)
	}

	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("new GET: %v", err)
	}
	getResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusMethodNotAllowed || getResp.Header.Get("Allow") != http.MethodPost {
		t.Fatalf("GET status=%d Allow=%q", getResp.StatusCode, getResp.Header.Get("Allow"))
	}

	largeBody := strings.Repeat(" ", maxHTTPRequestBytes+1)
	req, err = http.NewRequest(http.MethodPost, url, strings.NewReader(largeBody))
	if err != nil {
		t.Fatalf("new huge request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	hugeResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("huge POST: %v", err)
	}
	hugeResp.Body.Close()
	if hugeResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("huge body status = %d", hugeResp.StatusCode)
	}
}
