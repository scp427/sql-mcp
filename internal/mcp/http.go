package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
)

const maxHTTPRequestBytes = 1 << 20

// HTTPOptions controls HTTP transport trust decisions.
type HTTPOptions struct {
	// AllowNonLoopbackHost disables the default loopback-only Host check.
	AllowNonLoopbackHost bool
}

// HTTPHandler returns a handler serving the stateless MCP Streamable HTTP
// endpoint at /mcp. Requests receive a single application/json response and
// notifications or client responses receive 202 Accepted. Non-loopback Host
// headers are rejected unless explicitly allowed through HTTPHandlerWithOptions.
func (s *Server) HTTPHandler() http.Handler {
	return s.HTTPHandlerWithOptions(HTTPOptions{})
}

// HTTPHandlerWithOptions returns an HTTP handler with explicit trust options.
func (s *Server) HTTPHandlerWithOptions(opts HTTPOptions) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !opts.AllowNonLoopbackHost && !isLoopbackHost(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if !sameOrigin(r) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		s.handleHTTPPost(w, r)
	})
}

func isLoopbackHost(hostport string) bool {
	host := hostport
	if parsed, _, err := net.SplitHostPort(hostport); err == nil {
		host = parsed
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	if origin == "null" {
		return false
	}
	parsed, err := url.Parse(origin)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return false
	}
	return strings.EqualFold(parsed.Host, r.Host)
}

func (s *Server) handleHTTPPost(w http.ResponseWriter, r *http.Request) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		http.Error(w, "unsupported media type: want application/json", http.StatusUnsupportedMediaType)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxHTTPRequestBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}
	if len(bytes.TrimSpace(body)) == 0 {
		writeHTTPParseError(w, http.StatusBadRequest, "parse error: empty body")
		return
	}
	if !json.Valid(body) {
		writeHTTPParseError(w, http.StatusBadRequest, "parse error")
		return
	}

	var buf bytes.Buffer
	if err := s.handleMessage(r.Context(), body, &buf); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if buf.Len() == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(buf.Bytes()); err != nil {
		// The status and headers are already committed; a write failure means
		// the client disconnected while the response was being sent.
		return
	}
}

func writeHTTPParseError(w http.ResponseWriter, status int, message string) {
	var buf bytes.Buffer
	_ = writeRPCError(&buf, nullID(), codeParseError, message)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(buf.Bytes()); err != nil {
		// The status and headers are already committed; a write failure means
		// the client disconnected while the response was being sent.
		return
	}
}
