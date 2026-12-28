// Command sql-mcp serves SQL execution tools over MCP transports (stdio or
// HTTP) and can execute one SQL statement directly from the command line.
// Database connection details stay in the server-side config.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"sql-mcp/internal/config"
	"sql-mcp/internal/dbexec"
	"sql-mcp/internal/mcp"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runContext(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "sql-mcp:", err)
		os.Exit(1)
	}
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	return runContext(context.Background(), args, stdin, stdout, stderr)
}

func runContext(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("sql-mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "path to the YAML configuration file (default: $SQL_MCP_CONFIG or ~/.config/sql-mcp/config.yaml)")
	transport := fs.String("transport", "stdio", "MCP transport: stdio or http")
	listen := fs.String("listen", "127.0.0.1:8080", "HTTP listen address (used with --transport http)")
	showVersion := fs.Bool("version", false, "print version and exit")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *showVersion {
		fmt.Fprintf(stdout, "%s %s\n", mcp.ServerName, mcp.Version)
		return nil
	}

	rest := fs.Args()
	if len(rest) > 0 && (rest[0] == "exec" || rest[0] == "query") {
		return runExec(ctx, *configPath, rest[1:], stdout, stderr)
	}
	if len(rest) > 0 {
		return fmt.Errorf("unexpected arguments: %v", rest)
	}

	selectedTransport := strings.ToLower(strings.TrimSpace(*transport))
	switch selectedTransport {
	case "stdio", "http":
	default:
		return fmt.Errorf("unsupported transport %q (want stdio or http)", *transport)
	}

	path, err := resolveConfigPath(*configPath)
	if err != nil {
		return err
	}
	cfg, err := config.LoadFile(path)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	manager, err := dbexec.Open(cfg)
	if err != nil {
		return err
	}

	var serveErr error
	if selectedTransport == "stdio" {
		fmt.Fprintf(stderr, "%s %s serving %d datasource(s) over stdio\n", mcp.ServerName, mcp.Version, len(cfg.Datasources))
		serveErr = mcp.NewServer(manager).Serve(ctx, stdin, stdout)
	} else {
		ln, listenErr := net.Listen("tcp", *listen)
		if listenErr != nil {
			if closeErr := manager.Close(); closeErr != nil {
				return errors.Join(fmt.Errorf("listen %s: %w", *listen, listenErr), fmt.Errorf("close datasources: %w", closeErr))
			}
			return fmt.Errorf("listen %s: %w", *listen, listenErr)
		}
		fmt.Fprintf(stderr, "%s %s serving %d datasource(s) over http on http://%s/mcp\n", mcp.ServerName, mcp.Version, len(cfg.Datasources), ln.Addr())
		serveErr = serveHTTP(ctx, ln, manager)
	}
	closeErr := manager.Close()
	if serveErr != nil {
		return serveErr
	}
	if closeErr != nil {
		return fmt.Errorf("close datasources: %w", closeErr)
	}
	return nil
}

func runExec(ctx context.Context, globalConfigPath string, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("sql-mcp exec", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", globalConfigPath, "path to the YAML configuration file (default: $SQL_MCP_CONFIG or ~/.config/sql-mcp/config.yaml)")
	datasource := fs.String("datasource", "", "datasource alias (defaults to the configured default datasource)")
	maxRows := fs.Int("max-rows", dbexec.DefaultMaxRows, fmt.Sprintf("maximum rows returned for query statements (1-%d)", dbexec.MaxRowsLimit))
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: sql-mcp exec [--datasource NAME] [--max-rows N] SQL")
	}
	if *maxRows < 1 || *maxRows > dbexec.MaxRowsLimit {
		return fmt.Errorf("max-rows must be between 1 and %d", dbexec.MaxRowsLimit)
	}

	path, err := resolveConfigPath(*configPath)
	if err != nil {
		return err
	}
	cfg, err := config.LoadFile(path)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	manager, err := dbexec.Open(cfg)
	if err != nil {
		return err
	}
	result, execErr := manager.Execute(ctx, *datasource, fs.Arg(0), *maxRows)
	closeErr := manager.Close()
	if execErr != nil {
		return execErr
	}
	if closeErr != nil {
		return fmt.Errorf("close datasources: %w", closeErr)
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(result); err != nil {
		return fmt.Errorf("encode result: %w", err)
	}
	if _, err := stdout.Write(buf.Bytes()); err != nil {
		return fmt.Errorf("write result: %w", err)
	}
	return nil
}

func resolveConfigPath(flagPath string) (string, error) {
	if flagPath != "" {
		return flagPath, nil
	}
	if envPath := os.Getenv("SQL_MCP_CONFIG"); envPath != "" {
		return envPath, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve default config path: %w", err)
	}
	if strings.TrimSpace(home) == "" {
		return "", fmt.Errorf("resolve default config path: home directory is empty")
	}
	return filepath.Join(home, ".config", "sql-mcp", "config.yaml"), nil
}

func serveHTTP(ctx context.Context, ln net.Listener, executor mcp.Executor) error {
	server := mcp.NewServer(executor)
	handler := server.HTTPHandler()
	if addr, ok := ln.Addr().(*net.TCPAddr); ok && addr.IP != nil && !addr.IP.IsLoopback() {
		handler = server.HTTPHandlerWithOptions(mcp.HTTPOptions{AllowNonLoopbackHost: true})
	}
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ln)
	}()

	select {
	case err := <-errCh:
		if err == nil || errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdownErr := srv.Shutdown(shutdownCtx)
		serveErr := <-errCh
		if shutdownErr != nil {
			return fmt.Errorf("shutdown http server: %w", shutdownErr)
		}
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			return fmt.Errorf("http server: %w", serveErr)
		}
		return nil
	}
}
