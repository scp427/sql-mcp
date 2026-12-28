# sql-mcp

[English](README.md) | [简体中文](README.zh-CN.md)

一个用 Go 实现的 MCP（Model Context Protocol）服务，支持对 MySQL、PostgreSQL、SQLite 执行单条 SQL。数据库连接信息、账号密码、白名单和超时全部保存在服务端独立配置文件中，不会通过 MCP 工具参数或返回值暴露给 AI agent。

## 特性

- **配置只在服务端**：MCP 工具只接受数据源别名、SQL 和 `max_rows`，不接受也不返回 DSN、主机、账号或密码。
- **支持三种数据库**：MySQL（`go-sql-driver/mysql`）、PostgreSQL（`pgx/v5`）、SQLite（`modernc.org/sqlite`，纯 Go 驱动，不需要 CGO）。
- **默认只读**：`readonly` 未显式配置时默认为 `true`。只读模式仅允许 `SELECT`、`SHOW`、`DESCRIBE`/`DESC`、`EXPLAIN` 以及只读 `WITH` 查询。
- **只读双层保护**：除 SQL 守卫外，只读数据源每次查询前还会在数据库会话上启用只读模式：
  - MySQL：`SET SESSION TRANSACTION READ ONLY`（失败时回退尝试 `SET SESSION tx_read_only = 1`；MySQL 5.5 等不支持会话级只读的服务端会打印警告，并继续依赖 SQL 守卫与数据库账号权限）
  - PostgreSQL：`SET default_transaction_read_only = on`
  - SQLite：`PRAGMA query_only = ON`
- **库/表白名单**：`allow_databases` 与 `allow_tables` 默认不限制；配置后会在执行前检查 SQL 中的对象引用，包括 JOIN、写入语句与 DDL 目标。
- **仅允许单条 SQL**：分号分隔的多条语句会被拒绝。
- **错误脱敏**：数据库错误返回前会隐藏配置中的 DSN、主机、端口、用户名、密码、数据库/schema 名以及 SQLite 文件路径。
- **结果限制**：默认最多返回 100 行（上限 1000），单个单元格最长 4096 字节，整体输出约 256 KiB；超限时 `truncated: true`。非 UTF-8 二进制值以 `base64:` 前缀返回。
- **严格配置校验**：未知 YAML 字段、非法驱动、空字段、重复数据源名、非法白名单格式以及无效 DSN 都会在启动时直接报错。
- **懒连接**：启动时不 ping 数据库，数据库暂时不可用时服务仍可启动；每次 SQL 执行受 `timeout_seconds` 限制。
- **多种使用方式**：支持 stdio MCP 传输、无状态 Streamable HTTP（`POST /mcp`）以及直接执行 SQL 的 CLI `exec` 子命令，统一应用相同策略。

## 项目结构

```text
cmd/sql-mcp/          进程入口：参数解析、配置加载、stdio/HTTP MCP 服务与 CLI exec
internal/config/      YAML 配置加载、默认值与严格校验
internal/sqlguard/    方言感知的 SQL 词法与策略检查（只读、单语句、白名单）
internal/dbexec/      数据源连接池、只读会话、执行、结果截断与错误脱敏
internal/redact/      基于配置值的错误信息脱敏
internal/mcp/         MCP JSON-RPC 协议、stdio 与 HTTP 传输、工具定义
docs/decisions/       架构决策记录
config.example.yaml   三种数据源的配置示例
```

## 环境要求

- Go 1.27.2 或更高版本
- 至少一个可访问的数据库：MySQL、PostgreSQL 或 SQLite

## 部署

### 1. 构建二进制

```sh
git clone https://github.com/scp427/sql-mcp.git
cd sql-mcp
go build -trimpath -ldflags "-s -w" -o bin/sql-mcp ./cmd/sql-mcp
```

如需全局安装：

```sh
sudo install -m 0755 bin/sql-mcp /usr/local/bin/sql-mcp
```

### 2. 准备服务端配置

```sh
install -d -m 700 ~/.config/sql-mcp
cp config.example.yaml ~/.config/sql-mcp/config.yaml
chmod 600 ~/.config/sql-mcp/config.yaml
```

编辑 `~/.config/sql-mcp/config.yaml`，把示例 DSN 替换为真实连接串。该文件包含凭据，应仅允许服务运行用户读取，并与 AI agent 的文件系统权限隔离。

配置文件查找顺序：

1. `--config PATH`
2. 环境变量 `SQL_MCP_CONFIG`
3. `~/.config/sql-mcp/config.yaml`

指定位置的配置文件不存在或内容非法时，进程会直接报错退出。

### 3. 选择传输方式

**stdio**（默认）：由 MCP 客户端把 `sql-mcp` 作为子进程启动：

```sh
sql-mcp
# 或显式指定配置
sql-mcp --config /absolute/path/to/config.yaml
```

**HTTP**：作为常驻本地服务运行：

```sh
sql-mcp --transport http --listen 127.0.0.1:8080
```

MCP 端点为 `POST /mcp`。HTTP 模式本身不提供认证与 TLS；请保持默认回环监听，或放在带认证和 TLS 的反向代理之后，不要把服务直接暴露到公网。

### 4. 验证部署

```sh
sql-mcp --version
sql-mcp exec "SELECT 1 AS one"
```

启动参数：

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `--config PATH` | `$SQL_MCP_CONFIG` 或 `~/.config/sql-mcp/config.yaml` | 配置文件路径。 |
| `--transport` | `stdio` | 传输方式：`stdio` 或 `http`。 |
| `--listen ADDR` | `127.0.0.1:8080` | HTTP 监听地址，仅在 `--transport http` 时使用。 |
| `--version` | - | 打印版本并退出。 |

## 配置说明

配置为 YAML。顶层字段：

| 字段 | 必填 | 说明 |
| --- | --- | --- |
| `default_datasource` | 否 | 默认数据源别名，必须匹配已定义的 `datasources[].name`。未配置且只有一个数据源时自动使用该数据源。 |
| `datasources` | 是 | 至少一个数据源，`name` 必须唯一。 |

数据源字段：

| 字段 | 必填 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `name` | 是 | - | 暴露给 MCP 客户端的别名，不能包含空白且必须唯一。 |
| `driver` | 是 | - | `mysql`、`postgresql`（或 `postgres`，归一化为 `postgresql`）或 `sqlite`。 |
| `dsn` | 是 | - | 对应驱动的连接串。 |
| `readonly` | 否 | `true` | 为 `true` 时启用只读 SQL 守卫，并在服务端支持时启用只读数据库会话；写操作与 DDL 需显式设置为 `false`。MySQL 兼容服务端不支持会话级只读时会打印警告，SQL 守卫仍然生效。 |
| `database` | 否 | 空 | 未限定表名默认使用的数据库（MySQL）或 schema（PostgreSQL）。配置 `allow_databases` 时必须包含在白名单中。 |
| `allow_databases` | 否 | 空（不限制） | 允许访问的库/schema 列表。条目不能带点号，比较时去掉引号并区分大小写。 |
| `allow_tables` | 否 | 空（不限制） | 允许访问的表/对象列表，格式为 `table` 或 `schema.table`。配置后 SQL 中可解析的所有对象引用都必须命中白名单，包括 JOIN、写入、DDL 目标、视图、物化视图、触发器目标以及 `CREATE TABLE ... LIKE` 来源；无法识别目标对象的 DDL 会被拒绝。 |
| `timeout_seconds` | 否 | `30` | 单条 SQL 执行超时秒数，范围 1–3600。 |

DSN 示例：

- MySQL：`user:password@tcp(127.0.0.1:3306)/appdb?parseTime=true&charset=utf8mb4`
- PostgreSQL：`postgres://user:password@127.0.0.1:5432/appdb?sslmode=require`
- SQLite：`file:/absolute/path/to/app.db`；只读数据源可额外加 `?mode=ro` 作为保护。

白名单语义：

- `allow_databases` 与 `allow_tables` 都为空表示不限制对象，但仍受 `readonly` 和单语句限制。
- 配置 `allow_databases` 时，未限定库/schema 的引用使用 `database`；未配置 `database` 时未限定引用会被拒绝。
- 配置 `allow_tables` 时，`schema.table` 形式匹配限定引用；未限定引用使用 `database` 作为有效 schema 后匹配。比较精确且区分大小写（SQL 中带引号的标识符会先去掉引号再比较）。
- CTE 名称只在读取引用中豁免白名单检查；`INSERT`、`UPDATE`、`DELETE` 与 DDL 目标始终按真实对象检查。配置 `allow_tables` 后，无法解析目标的 DDL 按拒绝处理。
- 白名单只校验对象引用，不提供列级、行级或函数级权限控制；仍建议使用最小权限数据库账号。
- 配置错误会在启动时直接失败，不会静默忽略。

完整示例见 [`config.example.yaml`](config.example.yaml)。

## 使用介绍

### MCP 工具

两种传输方式提供相同的两个工具，支持协议版本 `2025-06-18`、`2025-03-26` 与 `2024-11-05`。

#### `list_datasources`

列出可用的数据源别名及其只读状态，以及默认数据源（若已配置）。不会返回驱动类型、DSN、主机、数据库名、白名单或超时配置。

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

参数：

| 参数 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `sql` | string | 是 | 单条 SQL 语句。 |
| `datasource` | string | 否 | 数据源别名；未配置默认数据源时必填。 |
| `max_rows` | integer | 否 | 查询最多返回的行数，1–1000，默认 100。 |

查询结果（包括带 `RETURNING` 的语句）：

```json
{
  "columns": ["id", "name"],
  "rows": [[1, "alpha"]],
  "row_count": 1,
  "truncated": false
}
```

非查询语句结果：

```json
{
  "rows_affected": 1,
  "last_insert_id": 4
}
```

`last_insert_id` 仅在驱动支持时返回（PostgreSQL 不返回）。策略拒绝、参数错误、超时或数据库执行出错时，工具结果设置 `isError: true`，错误文本放在 `content[0].text` 中；策略拒绝以 `SQL rejected: ...` 开头。

### MCP 客户端配置

stdio 客户端示例：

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

使用默认配置路径时可省略 `args`，也可以通过环境变量传入配置：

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

HTTP 客户端示例（先启动 `sql-mcp --transport http --listen 127.0.0.1:8080`）：

```json
{
  "mcpServers": {
    "sql": {
      "url": "http://127.0.0.1:8080/mcp"
    }
  }
}
```

### HTTP 使用

HTTP 传输在 `POST /mcp` 提供无状态 Streamable HTTP：

- POST JSON-RPC 请求返回单条 `application/json` 响应；通知与客户端响应返回 `202 Accepted` 且无响应体。
- 请求必须带 `Content-Type: application/json`；请求体上限 1 MiB。非法 JSON 返回 HTTP 400 与 JSON-RPC 错误 `-32700`。
- `GET /mcp` 与 `DELETE /mcp` 返回 `405 Method Not Allowed`（不提供服务端推送流或会话 ID）。
- 监听回环地址时拒绝非回环 `Host`（返回 403）；监听非回环地址时允许非回环 `Host`，但仍拒绝跨源请求。
- 带 `Origin` 的请求必须与请求 `Host` 同源；`Origin: null` 和跨源 `Origin` 返回 403。无 `Origin` 的非浏览器客户端请求允许通过。

调用示例：

```sh
curl -s http://127.0.0.1:8080/mcp \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
```

### CLI `exec`

`exec` 不经过 MCP 协议，直接以相同策略执行单条 SQL，输出单行 JSON：

```sh
sql-mcp exec [--config PATH] [--datasource NAME] [--max-rows N] SQL
```

示例：

```sh
sql-mcp exec "SELECT id, name FROM items ORDER BY id"
sql-mcp exec --datasource reporting_mysql --max-rows 20 "SELECT * FROM orders"
sql-mcp --config ./config.yaml exec "INSERT INTO items (name) VALUES ('gamma')"
```

- `--config` 可放在 `exec` 之前或之后。
- `--datasource` 未指定时使用配置的默认数据源；`--max-rows` 范围为 1–1000，默认 100。
- `exec` 是规范子命令，`query` 是等价别名。
- 输出 JSON 与 MCP `execute_sql` 相同：查询返回 `columns`/`rows`/`row_count`/`truncated`，写语句返回 `rows_affected`/`last_insert_id`。
- 失败时错误写入 stderr，退出码为 1，stdout 不输出结果；只读、白名单、单语句、超时和脱敏策略全部生效。

## 安全说明与限制

- **配置隔离**：MCP 工具与结果不会暴露配置细节。但这不替代进程隔离：如果 agent 在同一台机器上能读取配置文件，就能直接拿到凭据。请使用 `chmod 600`、独立系统用户、容器或沙箱隔离配置。
- **HTTP 无内置认证**：默认绑定 `127.0.0.1:8080`，通过回环 `Host` 校验与同源 `Origin` 校验降低浏览器 DNS rebinding 风险，但这些校验不是认证。任何非回环部署都必须放在带认证和 TLS 的反向代理、防火墙或隔离网络之后。
- **数据库账号最小权限**：只读模式有两层保护，但生产环境仍应尽量使用只读账号或只读副本。
- **保守的 SQL 守卫**：守卫使用方言感知的词法/语法分析，可能拒绝合法但少见的语句；配置 `allow_tables` 时，无法识别目标的 DDL 会被拒绝。遇到正常查询被误拒，应先向 `internal/sqlguard/guard_test.go` 增加回归用例，再调整分析逻辑。
- **只允许单条语句**：不支持多语句批量执行或事务脚本。
- **SQLite 单连接**：为保持 `:memory:` 一致性和避免写锁冲突，SQLite 连接池限制为单连接；只读 pragma 会按连接应用。
- **结果截断**：查询按行数、单元格字节数与整体输出字节数截断；需要精确统计全部行时应使用聚合查询。
- **stdio 按顺序处理**：请求受 `timeout_seconds` 限制；上下文取消或进程终止信号会中断阻塞读取并取消当前数据库执行，不支持并发请求。

## 开发与测试

```sh
gofmt -l .
go test ./...
go vet ./...
```

测试覆盖配置解析与校验、SQL 词法分析与只读/白名单策略（含 CTE 写目标、视图/物化视图/触发器/LIKE 与未知 DDL fail-closed）、错误脱敏、SQLite 实际执行（查询、写入、白名单、超时、截断）、MCP 协议（初始化、工具列表、调用、错误码、Content-Length 帧、通知处理、取消退出）、HTTP 端点（请求、202 通知、404/405/413/415、非法 JSON、Host/Origin 校验）、默认配置路径、CLI `exec` 以及 stdio/HTTP 端到端流程。MySQL 与 PostgreSQL 的 DSN 校验由单元测试覆盖；真实连接与只读会话行为依赖数据库环境，未包含在自动化测试中。

架构决策与权衡见 [`docs/decisions/implemented/2026-12-28-sql-mcp-architecture.md`](docs/decisions/implemented/2026-12-28-sql-mcp-architecture.md)。
