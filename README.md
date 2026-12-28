# sql-mcp

[English](README.md) | [简体中文](README.zh-CN.md)

A Go implementation of an MCP (Model Context Protocol) server for executing a single SQL statement against MySQL, PostgreSQL, or SQLite. Database connection details, credentials, allowlists, and timeouts stay in a server-side configuration file and are never exposed to the AI agent through MCP tools.

## Features

- **Server-side configuration only** — MCP tools accept a datasource alias, SQL, and `max_rows`; they never accept or return DSNs, hosts, usernames, or passwords.
- **Three database drivers** — MySQL (`go-sql-driver/mysql`), PostgreSQL (`pgx/v5`), and SQLite (`modernc.org/sqlite`, pure Go, no CGO).
- **Safe by default** — `readonly` defaults to `true`. Read-only mode allows only `SELECT`, `SHOW`, `DESCRIBE`/`DESC`, `EXPLAIN`, and read-only `WITH` queries.
- **Two layers of read-only protection** — SQL guard before execution plus a read-only database session for each query:
  - MySQL: `SET SESSION TRANSACTION READ ONLY` (falls back to `SET SESSION tx_read_only = 1`; servers without session-level read-only support, such as MySQL 5.5, log a warning and continue with the SQL guard and database account permissions)
  - PostgreSQL: `SET default_transaction_read_only = on`
  - SQLite: `PRAGMA query_only = ON`
- **Database and table allowlists** — `allow_databases` and `allow_tables` are unrestricted when omitted. When configured, object references in SQL are checked before execution, including JOINs, writes, and DDL targets.
- **Single-statement execution** — Multi-statement input separated by semicolons is rejected.
- **Error redaction** — DSNs, hosts, ports, usernames, passwords, database/schema names, and SQLite paths from configuration are redacted from database errors before returning them to clients.
- **Result limits** — Default 100 rows (maximum 1000), 4096 bytes per cell, and about 256 KiB of total output; truncated results set `truncated: true`. Non-UTF-8 binary values are returned with a `base64:` prefix.
- **Strict configuration validation** — Unknown YAML fields, invalid drivers, empty values, duplicate datasource names, invalid allowlist entries, and invalid DSNs fail at startup.
- **Lazy connections** — The server does not ping databases at startup, so it can start while a database is temporarily unavailable. Each SQL execution is bounded by `timeout_seconds`.
- **Multiple interfaces** — stdio MCP transport, stateless Streamable HTTP (`POST /mcp`), and a direct CLI `exec` subcommand that applies the same policy checks.

## Architecture

```text
cmd/sql-mcp/          Process entrypoint: flags, config loading, stdio/HTTP MCP server, CLI exec
internal/config/      YAML loading, defaults, strict validation
internal/sqlguard/    Dialect-aware SQL tokenizer and policy checks (read-only, single statement, allowlists)
internal/dbexec/      Connection pools, read-only sessions, execution, truncation, error redaction
internal/redact/      Redaction of configured values from error messages
internal/mcp/         MCP JSON-RPC protocol, stdio and HTTP transports, tool definitions
docs/decisions/       Architecture decision records
config.example.yaml   Example configuration for all three drivers
```

## Requirements

- Go 1.27.2 or newer
- At least one reachable database: MySQL, PostgreSQL, or SQLite

## Deployment

### 1. Build the binary

```sh
git clone https://github.com/scp427/sql-mcp.git
cd sql-mcp
go build -trimpath -ldflags "-s -w" -o bin/sql-mcp ./cmd/sql-mcp
```

Install it system-wide if needed:

```sh
sudo install -m 0755 bin/sql-mcp /usr/local/bin/sql-mcp
```

### 2. Prepare the server configuration

```sh
install -d -m 700 ~/.config/sql-mcp
cp config.example.yaml ~/.config/sql-mcp/config.yaml
chmod 600 ~/.config/sql-mcp/config.yaml
```

Edit `~/.config/sql-mcp/config.yaml` and replace the example DSNs with real connection strings. The file contains credentials; keep it readable only by the service user and isolated from the agent's filesystem access.

Configuration lookup order:

1. `--config PATH`
2. `SQL_MCP_CONFIG` environment variable
3. `~/.config/sql-mcp/config.yaml`

If the selected configuration file does not exist or is invalid, the process exits with an error.

### 3. Choose a transport

**stdio** (default) — the MCP client starts `sql-mcp` as a child process:

```sh
sql-mcp
# or with an explicit config
sql-mcp --config /absolute/path/to/config.yaml
```

**HTTP** — run a long-lived local service:

```sh
sql-mcp --transport http --listen 127.0.0.1:8080
```

The MCP endpoint is `POST /mcp`. HTTP mode has no built-in authentication or TLS; keep the default loopback bind or place it behind an authenticating, TLS-terminating reverse proxy. Do not expose it publicly as-is.

### 4. Verify the deployment

```sh
sql-mcp --version
sql-mcp exec "SELECT 1 AS one"
```

Startup flags:

| Flag | Default | Description |
| --- | --- | --- |
| `--config PATH` | `$SQL_MCP_CONFIG` or `~/.config/sql-mcp/config.yaml` | Server configuration file. |
| `--transport` | `stdio` | Transport: `stdio` or `http`. |
| `--listen ADDR` | `127.0.0.1:8080` | HTTP listen address (used only with `--transport http`). |
| `--version` | - | Print version and exit. |

## Configuration

Configuration is YAML. Top-level fields:

| Field | Required | Description |
| --- | --- | --- |
| `default_datasource` | No | Alias of the default datasource; must match a defined `datasources[].name`. If omitted and exactly one datasource is defined, that datasource becomes the default. |
| `datasources` | Yes | At least one datasource; names must be unique. |

Datasource fields:

| Field | Required | Default | Description |
| --- | --- | --- | --- |
| `name` | Yes | - | Alias exposed to MCP clients. Must not contain whitespace and must be unique. |
| `driver` | Yes | - | `mysql`, `postgresql` (or `postgres`), or `sqlite`. |
| `dsn` | Yes | - | Driver-specific connection string. |
| `readonly` | No | `true` | When `true`, enables the read-only SQL guard and, where supported by the server, a read-only database session. Writes and DDL require explicitly setting `false`. MySQL-compatible servers without session-level read-only support log a warning and keep the SQL guard active. |
| `database` | No | empty | Default database (MySQL) or schema (PostgreSQL), used for unqualified table references. Must be in `allow_databases` when that allowlist is configured. |
| `allow_databases` | No | empty (unrestricted) | Allowed database/schema names. Entries must not contain dots; comparison is quote-stripped and case-sensitive. |
| `allow_tables` | No | empty (unrestricted) | Allowed tables/objects as `table` or `schema.table`. When configured, all resolvable object references in SQL must match, including JOINs, writes, DDL targets, views, materialized views, trigger targets, and `CREATE TABLE ... LIKE` sources. DDL whose targets cannot be identified is rejected. |
| `timeout_seconds` | No | `30` | Per-statement timeout in seconds, range 1–3600. |

Example DSNs:

- MySQL: `user:password@tcp(127.0.0.1:3306)/appdb?parseTime=true&charset=utf8mb4`
- PostgreSQL: `postgres://user:password@127.0.0.1:5432/appdb?sslmode=require`
- SQLite: `file:/absolute/path/to/app.db`; add `?mode=ro` for read-only datasources as an extra safeguard.

Allowlist semantics:

- Empty `allow_databases` and `allow_tables` mean no object restriction; `readonly` and single-statement checks still apply.
- With `allow_databases`, unqualified references use `database`. If `database` is not configured, unqualified references are rejected.
- With `allow_tables`, qualified references match `schema.table`; unqualified references are resolved with `database` as the effective schema. Comparison is exact and case-sensitive (quoted identifiers are unquoted before comparison).
- CTE names are exempt from allowlist checks only for read references. `INSERT`, `UPDATE`, `DELETE`, and DDL targets are always checked as real objects. With `allow_tables` configured, DDL with unresolvable targets is rejected.
- Allowlists check object references only; they do not provide column-, row-, or function-level authorization. Use a least-privilege database account as well.
- Invalid configuration fails fast at startup and is never silently ignored.

See [`config.example.yaml`](config.example.yaml) for a complete example covering all three drivers.

## Usage

### MCP tools

Both transports expose the same two tools and support protocol versions `2025-06-18`, `2025-03-26`, and `2024-11-05`.

#### `list_datasources`

Lists available datasource aliases and their read-only status, plus the default datasource if configured. It never returns drivers, DSNs, hosts, database names, allowlists, or timeouts.

```json
{
  "datasources": [
    {"name": "app_sqlite", "read_only": true},
    {"name": "reporting_mysql", "read_only": true}
  ],
  "default": "app_sqlite"
}
```

#### `execute_sql`

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `sql` | string | Yes | A single SQL statement. |
| `datasource` | string | No | Datasource alias. Required when no default datasource is configured. |
| `max_rows` | integer | No | Maximum rows returned by a query, 1–1000, default 100. |

Query results (including statements with `RETURNING`):

```json
{
  "columns": ["id", "name"],
  "rows": [[1, "alpha"]],
  "row_count": 1,
  "truncated": false
}
```

Non-query results:

```json
{
  "rows_affected": 1,
  "last_insert_id": 4
}
```

`last_insert_id` is returned only when supported by the driver (not returned by PostgreSQL). Rejected statements, invalid arguments, timeouts, and database errors set `isError: true` in the tool result and place the message in `content[0].text`. Policy rejections start with `SQL rejected: ...`.

### MCP client configuration

stdio client example:

```json
{
  "mcpServers": {
    "sql": {
      "command": "/absolute/path/to/sql-mcp",
      "args": ["--config", "/absolute/path/to/config.yaml"]
    }
  }
}
```

When using the default config path, `args` can be omitted. Alternatively pass `SQL_MCP_CONFIG`:

```json
{
  "mcpServers": {
    "sql": {
      "command": "/absolute/path/to/sql-mcp",
      "env": {
        "SQL_MCP_CONFIG": "/absolute/path/to/config.yaml"
      }
    }
  }
}
```

HTTP client example (after starting `sql-mcp --transport http --listen 127.0.0.1:8080`):

```json
{
  "mcpServers": {
    "sql": {
      "url": "http://127.0.0.1:8080/mcp"
    }
  }
}
```

### HTTP usage

The HTTP transport is a stateless Streamable HTTP endpoint at `POST /mcp`:

- POST JSON-RPC requests return a single `application/json` response; notifications and client responses return `202 Accepted` with no body.
- Requests must use `Content-Type: application/json`; maximum body size is 1 MiB. Malformed JSON returns HTTP 400 with JSON-RPC error `-32700`.
- `GET /mcp` and `DELETE /mcp` return `405 Method Not Allowed` (no server push stream or session IDs).
- When listening on a loopback address, non-loopback `Host` headers are rejected with 403. Non-loopback listeners allow non-loopback `Host` but still reject cross-origin requests.
- Any request with an `Origin` header must be same-origin with the request `Host`; `Origin: null` and cross-origin origins return 403. Requests without `Origin` (non-browser clients) are allowed.

Example:

```sh
curl -s http://127.0.0.1:8080/mcp \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
```

### CLI `exec`

`exec` bypasses MCP and runs one statement with the same read-only, allowlist, single-statement, timeout, redaction, and truncation policies. The result is written to stdout as a single line of JSON.

```sh
sql-mcp exec [--config PATH] [--datasource NAME] [--max-rows N] SQL
```

Examples:

```sh
sql-mcp exec "SELECT id, name FROM items ORDER BY id"
sql-mcp exec --datasource reporting_mysql --max-rows 20 "SELECT * FROM orders"
sql-mcp --config ./config.yaml exec "INSERT INTO items (name) VALUES ('gamma')"
```

- `--config` can appear before or after `exec`.
- `--datasource` defaults to the configured default datasource; `--max-rows` ranges from 1 to 1000 (default 100).
- `exec` is the canonical subcommand; `query` is an alias.
- Output JSON matches MCP `execute_sql`: `columns`/`rows`/`row_count`/`truncated` for queries, or `rows_affected`/`last_insert_id` for writes.
- Failures write an error to stderr, exit with status 1, and produce no stdout result.

## Security notes and limitations

- **Configuration isolation** — MCP tools and results never expose configuration details. This does not replace process isolation: if the agent can read the config file on the same host, it can read credentials directly. Protect the file with `chmod 600`, a dedicated OS user, a container, or a sandbox.
- **HTTP is not authenticated** — Default binding is `127.0.0.1:8080`, with loopback `Host` validation and same-origin `Origin` checks to reduce browser DNS rebinding risk. These checks are not authentication. Put any non-loopback deployment behind an authenticating TLS reverse proxy, firewall, or isolated network.
- **Least-privilege database accounts** — Read-only mode is enforced twice, but production databases should still use read-only accounts or replicas where possible.
- **Conservative SQL guard** — The guard uses dialect-aware lexical/syntactic analysis and may reject valid but uncommon statements. With `allow_tables`, DDL it cannot recognize is rejected. Report false rejections by adding a regression case to `internal/sqlguard/guard_test.go` before changing the analyzer.
- **Single statements only** — Multi-statement batches and transaction scripts are not supported.
- **SQLite single connection** — The SQLite pool is limited to one connection for `:memory:` consistency and write-lock avoidance; the read-only pragma is applied per connection.
- **Result truncation** — Results are truncated by row count, per-cell bytes, and total output size; use aggregate queries when exact totals are required.
- **stdio is sequential** — Requests are processed in order under `timeout_seconds`; cancellation or termination signals interrupt blocked reads and the active database execution. Concurrent requests are not supported over stdio.

## Development

```sh
gofmt -l .
go test ./...
go vet ./...
```

Tests cover config parsing and validation, SQL tokenization and read-only/allowlist policies (including CTE write targets, views/materialized views/triggers/LIKE, and fail-closed unknown DDL), error redaction, real SQLite execution (queries, writes, allowlists, timeouts, truncation), the MCP protocol (initialization, tool listing, calls, error codes, Content-Length framing, notification handling, cancellation), HTTP endpoints (requests, 202 notifications, 404/405/413/415, malformed JSON, Host/Origin checks), default config lookup, CLI `exec`, and stdio/HTTP end-to-end flows. MySQL and PostgreSQL DSN validation is covered by unit tests; live connections and read-only session behavior are not part of the automated test suite.

See [`docs/decisions/implemented/2026-12-28-sql-mcp-architecture.md`](docs/decisions/implemented/2026-12-28-sql-mcp-architecture.md) for architecture decisions and trade-offs.
