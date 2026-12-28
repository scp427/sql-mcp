// Package mcp implements the Model Context Protocol stdio transport and the
// SQL tools exposed to AI agents.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"sql-mcp/internal/dbexec"
)

const (
	// ServerName is the MCP serverInfo name.
	ServerName = "sql-mcp"
	// Version is the MCP serverInfo version.
	Version = "0.1.0"
)

var supportedProtocolVersions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

// Executor is the database-facing part needed by the MCP tools.
type Executor interface {
	Names() []string
	IsReadOnly(name string) bool
	DefaultName() string
	Execute(ctx context.Context, sourceName, sqlText string, maxRows int) (any, error)
}

// Server serves MCP requests over a stdio-like stream.
type Server struct {
	executor Executor
}

// NewServer creates an MCP server backed by executor.
func NewServer(executor Executor) *Server {
	return &Server{executor: executor}
}

// Serve reads newline-delimited JSON-RPC messages (and LSP-style
// Content-Length framed messages) until the input reaches EOF.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	readCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		<-readCtx.Done()
		if closer, ok := r.(io.Closer); ok {
			// Closing the input unblocks a pending read during shutdown; the
			// resulting read error is discarded because readCtx is done.
			_ = closer.Close()
		}
	}()

	type readResult struct {
		msg []byte
		err error
	}
	messages := make(chan readResult)
	go func() {
		reader := bufio.NewReader(r)
		for {
			msg, err := readMessage(reader)
			select {
			case messages <- readResult{msg: msg, err: err}:
			case <-readCtx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()

	for {
		select {
		case <-readCtx.Done():
			return nil
		case result := <-messages:
			if result.err != nil {
				if errors.Is(result.err, io.EOF) {
					return nil
				}
				return result.err
			}
			if len(bytes.TrimSpace(result.msg)) == 0 {
				continue
			}
			if err := s.handleMessage(readCtx, result.msg, w); err != nil {
				return err
			}
		}
	}
}

func readMessage(r *bufio.Reader) ([]byte, error) {
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) {
				if trimmed := strings.TrimSpace(line); trimmed != "" {
					return []byte(trimmed), nil
				}
				return nil, io.EOF
			}
			return nil, err
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(strings.ToLower(trimmed), "content-length:") {
			rawLen := strings.TrimSpace(trimmed[len("content-length:"):])
			n, convErr := strconv.Atoi(rawLen)
			if convErr != nil || n < 0 {
				return nil, fmt.Errorf("invalid Content-Length header")
			}
			for {
				header, headerErr := r.ReadString('\n')
				if headerErr != nil {
					if errors.Is(headerErr, io.EOF) {
						return nil, io.ErrUnexpectedEOF
					}
					return nil, headerErr
				}
				if strings.TrimSpace(header) == "" {
					break
				}
			}
			body := make([]byte, n)
			if _, readErr := io.ReadFull(r, body); readErr != nil {
				return nil, readErr
			}
			return body, nil
		}
		return []byte(trimmed), nil
	}
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

const (
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternalError  = -32603
)

func nullID() json.RawMessage { return json.RawMessage("null") }

func writeJSON(w io.Writer, v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	_, err := w.Write(buf.Bytes())
	return err
}

func writeResult(w io.Writer, id json.RawMessage, result any) error {
	raw, err := json.Marshal(result)
	if err != nil {
		return writeRPCError(w, id, codeInternalError, "failed to encode response")
	}
	return writeJSON(w, response{JSONRPC: "2.0", ID: id, Result: raw})
}

func writeRPCError(w io.Writer, id json.RawMessage, code int, message string) error {
	if len(id) == 0 {
		id = nullID()
	}
	return writeJSON(w, response{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &rpcError{Code: code, Message: message},
	})
}

func (s *Server) handleMessage(ctx context.Context, msg []byte, w io.Writer) error {
	if !json.Valid(msg) {
		return writeRPCError(w, nullID(), codeParseError, "parse error")
	}
	var req request
	if err := json.Unmarshal(msg, &req); err != nil {
		return writeRPCError(w, nullID(), codeInvalidRequest, "invalid request")
	}

	// Responses from the client (for example to sampling requests) are
	// accepted and ignored.
	if req.Method == "" && (len(req.Result) > 0 || len(req.Error) > 0) {
		return nil
	}

	hasID := len(req.ID) > 0
	if req.JSONRPC != "2.0" || req.Method == "" {
		if !hasID {
			return writeRPCError(w, nullID(), codeInvalidRequest, "invalid request")
		}
		return writeRPCError(w, req.ID, codeInvalidRequest, "invalid request")
	}

	// Notifications never receive a response.
	if !hasID {
		return nil
	}

	switch req.Method {
	case "initialize":
		return s.handleInitialize(w, req)
	case "ping":
		return writeResult(w, req.ID, struct{}{})
	case "tools/list":
		return writeResult(w, req.ID, map[string]any{"tools": s.tools()})
	case "tools/call":
		return s.handleToolsCall(ctx, w, req)
	default:
		return writeRPCError(w, req.ID, codeMethodNotFound, "method not found")
	}
}

type initializeParams struct {
	ProtocolVersion string `json:"protocolVersion"`
}

type initializeResult struct {
	ProtocolVersion string         `json:"protocolVersion"`
	Capabilities    map[string]any `json:"capabilities"`
	ServerInfo      map[string]any `json:"serverInfo"`
}

func (s *Server) handleInitialize(w io.Writer, req request) error {
	var params initializeParams
	if len(req.Params) > 0 && string(bytes.TrimSpace(req.Params)) != "null" {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return writeRPCError(w, req.ID, codeInvalidParams, "invalid params")
		}
	}
	result := initializeResult{
		ProtocolVersion: negotiateProtocolVersion(params.ProtocolVersion),
		Capabilities: map[string]any{
			"tools": map[string]any{"listChanged": false},
		},
		ServerInfo: map[string]any{
			"name":    ServerName,
			"version": Version,
		},
	}
	return writeResult(w, req.ID, result)
}

func negotiateProtocolVersion(requested string) string {
	if requested == "" {
		return supportedProtocolVersions[0]
	}
	for _, v := range supportedProtocolVersions {
		if v == requested {
			return v
		}
	}
	return supportedProtocolVersions[0]
}

func (s *Server) tools() []map[string]any {
	return []map[string]any{
		{
			"name":        "execute_sql",
			"description": "Execute exactly one SQL statement against a configured datasource. The server enforces the datasource's read-only mode and object allowlists; rejected statements return an error. Query statements (for example SELECT, SHOW, DESCRIBE, EXPLAIN) return columns, rows, row_count, and truncated. Other statements return rows_affected and, when supported, last_insert_id.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"sql": map[string]any{
						"type":        "string",
						"description": "One SQL statement to execute without a trailing multi-statement batch.",
					},
					"datasource": map[string]any{
						"type":        "string",
						"description": "Datasource alias from list_datasources. Optional when a default datasource is configured.",
					},
					"max_rows": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     dbexec.MaxRowsLimit,
						"default":     dbexec.DefaultMaxRows,
						"description": "Maximum number of rows returned for query statements.",
					},
				},
				"required":             []string{"sql"},
				"additionalProperties": false,
			},
		},
		{
			"name":        "list_datasources",
			"description": "List configured datasource aliases and whether each is read-only, plus the default datasource when configured. Connection details and allowlist configuration are not exposed.",
			"inputSchema": map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"additionalProperties": false,
			},
		},
	}
}

type callToolParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type contentItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolResult struct {
	Content []contentItem `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

func toolSuccess(text string) toolResult {
	return toolResult{Content: []contentItem{{Type: "text", Text: text}}}
}

func toolError(text string) toolResult {
	return toolResult{Content: []contentItem{{Type: "text", Text: text}}, IsError: true}
}

func (s *Server) handleToolsCall(ctx context.Context, w io.Writer, req request) error {
	var params callToolParams
	if len(req.Params) == 0 || string(bytes.TrimSpace(req.Params)) == "null" {
		return writeRPCError(w, req.ID, codeInvalidParams, "invalid params")
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return writeRPCError(w, req.ID, codeInvalidParams, "invalid params")
	}
	if params.Name == "" {
		return writeRPCError(w, req.ID, codeInvalidParams, "invalid params: tool name is required")
	}

	switch params.Name {
	case "list_datasources":
		return s.callListDatasources(w, req.ID, params.Arguments)
	case "execute_sql":
		return s.callExecuteSQL(ctx, w, req.ID, params.Arguments)
	default:
		return writeRPCError(w, req.ID, codeInvalidParams, fmt.Sprintf("unknown tool: %s", params.Name))
	}
}

type executeArgs struct {
	SQL        *string `json:"sql"`
	Datasource string  `json:"datasource"`
	MaxRows    *int    `json:"max_rows"`
}

func decodeStrictArguments(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return fmt.Errorf("unexpected trailing data")
	}
	return nil
}

func (s *Server) callExecuteSQL(ctx context.Context, w io.Writer, id json.RawMessage, arguments json.RawMessage) error {
	var args executeArgs
	if err := decodeStrictArguments(arguments, &args); err != nil {
		return writeResult(w, id, toolError("invalid arguments: "+err.Error()))
	}
	if args.SQL == nil || strings.TrimSpace(*args.SQL) == "" {
		return writeResult(w, id, toolError("invalid arguments: sql is required"))
	}
	maxRows := dbexec.DefaultMaxRows
	if args.MaxRows != nil {
		if *args.MaxRows < 1 || *args.MaxRows > dbexec.MaxRowsLimit {
			return writeResult(w, id, toolError(fmt.Sprintf("invalid arguments: max_rows must be between 1 and %d", dbexec.MaxRowsLimit)))
		}
		maxRows = *args.MaxRows
	}

	result, err := s.executor.Execute(ctx, args.Datasource, *args.SQL, maxRows)
	if err != nil {
		return writeResult(w, id, toolError(err.Error()))
	}
	payload, err := json.Marshal(result)
	if err != nil {
		return writeResult(w, id, toolError("failed to encode result"))
	}
	return writeResult(w, id, toolSuccess(string(payload)))
}

type datasourceInfo struct {
	Name     string `json:"name"`
	ReadOnly bool   `json:"read_only"`
}

type listDatasourcesResult struct {
	Datasources []datasourceInfo `json:"datasources"`
	Default     string           `json:"default,omitempty"`
}

func (s *Server) callListDatasources(w io.Writer, id json.RawMessage, arguments json.RawMessage) error {
	var empty struct{}
	if err := decodeStrictArguments(arguments, &empty); err != nil {
		return writeResult(w, id, toolError("invalid arguments: "+err.Error()))
	}
	names := s.executor.Names()
	result := listDatasourcesResult{
		Datasources: make([]datasourceInfo, 0, len(names)),
		Default:     s.executor.DefaultName(),
	}
	for _, name := range names {
		result.Datasources = append(result.Datasources, datasourceInfo{
			Name:     name,
			ReadOnly: s.executor.IsReadOnly(name),
		})
	}
	payload, err := json.Marshal(result)
	if err != nil {
		return writeResult(w, id, toolError("failed to encode result"))
	}
	return writeResult(w, id, toolSuccess(string(payload)))
}
