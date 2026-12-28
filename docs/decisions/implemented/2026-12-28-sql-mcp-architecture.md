# Decision: 独立配置的只读优先多数据库 MCP SQL 服务

Status: implemented

## Problem

AI agent 需要通过 MCP 执行单条 SQL 查询或受控写入，同时满足以下约束：

- 数据库的驱动类型、DSN、账号、密码、主机、库名与白名单配置只存在于服务端配置文件中，不出现在 MCP 工具参数、工具列表、工具结果或错误文本里。
- 同一服务支持 MySQL、PostgreSQL 与 SQLite 三种数据库，不需要 CGO。
- 服务启动时可以选择 stdio 或 HTTP 传输；默认配置文件位于 `~/.config/sql-mcp/config.yaml`。
- 除 MCP 外，命令行可以直接执行单条 SQL，并复用与 MCP 相同的安全策略。
- 只读行为默认开启且可配置；只读数据源只允许 `SELECT`、`SHOW`、`DESCRIBE/DESC`、`EXPLAIN` 以及只读 `WITH` 查询，其他更新类语句在到达数据库前被拒绝。
- 库/schema 与表的白名单默认不限制，配置后 SQL 中可解析的对象引用必须落在白名单内，包括 JOIN、写入语句与 DDL 目标；CTE 名称只豁免读取引用，配置表白名单时无法识别目标的 DDL 按拒绝处理。
- 仅执行单条 SQL；配置或白名单写错时启动即失败，不静默降级。

## Decision

采用一个用 Go 编写的单二进制服务（模块 `sql-mcp`）。配置保存在服务端独立的 YAML 文件中，MCP 工具面只暴露数据源别名、只读标志与默认别名；同一进程按参数提供 stdio、HTTP 与 CLI `exec` 三种入口。

### 协议、传输与工具面

- MCP 工具固定为两个：`list_datasources` 与 `execute_sql`，两种传输共享同一套 JSON-RPC 分发和工具定义。
  - `list_datasources` 无参数，返回 `{name, read_only}` 列表和可选的 `default`。
  - `execute_sql` 接受必填 `sql`，可选 `datasource` 与 `max_rows`（1–1000，默认 100）。
- stdio 是默认传输：输出为单行 JSON-RPC 消息，输入同时兼容换行分隔的 JSON-RPC 与 `Content-Length` 帧；单个请求按输入顺序处理。
- HTTP 传输通过 `--transport http --listen ADDR` 启用，默认监听 `127.0.0.1:8080`，端点为 `POST /mcp`。它实现无状态 Streamable HTTP：
  - POST JSON-RPC 请求返回 `application/json` 单条响应；通知与客户端响应返回 `202 Accepted` 且无响应体。
  - 请求必须声明 `Content-Type: application/json`（允许带 charset 参数），否则返回 415；请求体上限 1 MiB，超限返回 413；空请求体或非法 JSON 返回 400 与 JSON-RPC `-32700` 解析错误。
  - `GET /mcp` 与 `DELETE /mcp` 返回 405 并声明 `Allow: POST`；其他路径返回 404。服务不分配 `Mcp-Session-Id`，也不提供服务端推送流。
  - 每个 HTTP 请求独立处理，使用请求上下文；客户端断开连接会取消执行中的数据库查询。
  - 监听回环地址时校验 `Host` 为回环主机并拒绝其他值；任意监听地址下，带 `Origin` 的请求必须与请求 `Host` 同源，`Origin: null` 与跨源请求返回 403。监听非回环地址时允许非回环 `Host`。
  - HTTP 模式本身不提供认证与 TLS，默认仅绑定回环地址；对外暴露需要外部反向代理或网络隔离。
- `execute_sql` 的 `datasource` 是配置中的别名，不接收驱动类型、DSN、库名或凭据。工具入参使用严格 JSON 解码，未知字段被拒绝；超限的 `max_rows` 在调用执行层前被拒绝。
- `initialize` 只声明 `tools` 能力；客户端响应消息被忽略，通知不产生响应，未知方法返回 `-32601`，未知工具返回 `-32602`。支持带 `tools` 能力的协议版本 `2025-06-18`、`2025-03-26`、`2024-11-05`。

### 配置、默认路径与 CLI

- 配置字段为顶层 `default_datasource`、`datasources`，以及每个数据源的 `name`、`driver`、`dsn`、`readonly`、`database`、`allow_databases`、`allow_tables`、`timeout_seconds`。YAML 使用严格模式解析，未知字段、多文档输入、重复名称、非法驱动、无效 DSN 与格式错误的白名单均使启动失败并指出数据源名称。
- 配置文件按 `--config PATH`、环境变量 `SQL_MCP_CONFIG`、`~/.config/sql-mcp/config.yaml` 的顺序解析。默认路径由当前用户主目录的 `.config/sql-mcp/config.yaml` 组成；默认文件不存在或主目录不可用时直接报错，不静默跳过。
- `readonly` 缺省为 `true`，只有显式为 `false` 才允许写入；`timeout_seconds` 缺省 30，范围 1–3600；未配置 `default_datasource` 且只有一个数据源时该数据源作为默认。
- 驱动映射为 `go-sql-driver/mysql`、`jackc/pgx/v5/stdlib` 与纯 Go 的 `modernc.org/sqlite`。DSN 在启动时按对应驱动的解析器校验，但数据库连接按需建立；启动阶段不 ping 数据库，数据库暂时不可用不影响服务响应其他数据源。
- SQLite 连接池限制为单连接，保证 `:memory:` 与文件数据库上的会话设置和写入行为一致。
- CLI 入口为 `sql-mcp exec [--config PATH] [--datasource NAME] [--max-rows N] SQL`，`query` 为等价别名；`--config` 可以放在 `exec` 之前或之后。命令加载同一配置文件，直接调用 `dbexec.Manager.Execute`，不经过 MCP 帧封装。
- CLI 将 `QueryResult` 或 `ExecResult` 以单行 JSON 写到 stdout；策略拒绝、参数错误、超时与数据库错误写到 stderr 并使进程以退出码 1 结束，stdout 不输出部分结果。`--max-rows` 范围 1–1000，默认 100。

### 只读与白名单的双层执行

- SQL 守卫基于按方言配置的词法分析器，而非字符串前缀匹配。词法分析处理单引号字符串、反引号/双引号标识符、PostgreSQL 美元引用、`--`/`#`/`/* */` 注释与嵌套块注释，再按分号判断是否为单条语句。
- 只读策略检查首关键字、写入与 DDL 关键字、`EXPLAIN` 目标以及 `WITH` 的主体语句。只读模式下允许 `SELECT`、`SHOW`、`DESCRIBE/DESC`、`EXPLAIN`、只读 `WITH`，拒绝 `INSERT`、`UPDATE`、`DELETE`、`REPLACE`、`MERGE`、`CREATE`、`ALTER`、`DROP`、`TRUNCATE`、`GRANT`、`CALL`、`EXECUTE`、事务控制等语句。`EXPLAIN ANALYZE SELECT` 属于只读，`EXPLAIN ANALYZE` 针对写入语句时被拒绝。
- 白名单策略从 SQL 中提取表与 schema 引用，覆盖 `FROM`、`JOIN`、`USING`、`INTO`、`UPDATE`、`TABLE`、DDL 目标（含视图、物化视图、触发器目标、`CREATE TABLE ... LIKE` 来源）与子查询中的引用；写目标与 DDL 目标不因 CTE 同名而豁免。`allow_databases` 为空表示不限制库/schema，`allow_tables` 为空表示不限制表；配置后，限定引用按 `schema.table` 比较，未限定引用使用数据源的 `database` 作为有效 schema 后比较。比较在去掉引号后区分大小写；配置 `allow_databases` 时 `database` 必须属于白名单，未限定引用缺少可用默认 schema 时拒绝。配置 `allow_tables` 时，无法识别目标对象的 DDL 直接拒绝。
- 守卫是第一层拒绝；对只读数据源，每次执行还在对应数据库会话启用只读模式：MySQL 执行 `SET SESSION TRANSACTION READ ONLY`，失败时回退尝试 `SET SESSION tx_read_only = 1`；PostgreSQL 执行 `SET default_transaction_read_only = on`，SQLite 执行 `PRAGMA query_only = ON`。MySQL 5.5 等不支持会话级只读的服务端打印一次警告，并继续依赖 SQL 守卫与数据库账号权限。写数据源需要显式 `readonly: false`。
- 写语句与查询通过驱动执行结果区分：有结果集的语句（包括带 `RETURNING` 的写入）返回 `columns`、`rows`、`row_count`、`truncated`，其他语句返回 `rows_affected`，驱动支持时附带 `last_insert_id`。

### 结果、错误与隔离边界

- 查询结果默认最多 100 行、上限 1000 行；单个单元格截断到 4096 字节，整体输出约 256 KiB，超限时 `truncated` 为 `true`。文本截断保持 UTF-8 合法并追加截断标记，非 UTF-8 字节以 `base64:` 前缀返回。
- 数据库错误返回前按配置值替换敏感字符串：DSN、库名/schema、主机（包括从 `host:port` 拆出的主机）、端口、用户名、密码与 SQLite 文件路径，按长度从长到短替换。查询超时返回固定超时错误，取消返回固定取消错误，其余错误在经过脱敏后返回。
- 安全边界是 MCP 协议层与 CLI 输出不携带配置。若 agent 与服务共享文件系统且有权读取配置文件，仍需通过文件权限、独立用户、容器或沙箱隔离配置与数据库网络；数据库账号也应按最小权限配置。HTTP 模式的无认证监听需要额外的网络访问控制。

## Alternatives considered

- **在 MCP 工具参数中传递 DSN 或数据库配置**：AI agent 必须知道并传递凭据，配置会进入对话、工具参数和日志，无法满足配置不可见的目标，因此否决。
- **只提供 stdio 或只提供 HTTP**：桌面 MCP 客户端通常以子进程方式使用 stdio，而远程或无子进程集成需要 HTTP；两种传输共享 JSON-RPC 分发与工具定义，额外代码仅在 I/O 层，因此同时保留 stdio 默认与可选 HTTP。
- **HTTP 传输实现完整会话管理、SSE 推送与 DELETE 会话终止**：当前两个工具都是无状态的一问一答，没有服务端发起请求；会话 ID 与事件流增加生命周期和并发清理负担，因此采用单 JSON 响应、通知返回 202、GET/DELETE 返回 405 的无状态实现。
- **在 HTTP 服务内实现认证与 TLS**：需要用户管理证书与令牌，超出数据库配置隔离的目标；默认绑定回环地址，远程访问交给反向代理与网络访问控制，因此不在进程内实现认证。
- **CLI 通过 MCP stdio JSON-RPC 调用自身**：需要额外构造初始化、工具调用与响应解析，且不支持直接传参以外的用途；直接调用 `dbexec.Manager.Execute` 复用同一策略和执行层，输出简单的 JSON 结果。
- **将 `~/.config/sql-mcp/config.yaml` 替换为 `os.UserConfigDir()` 或 `XDG_CONFIG_HOME` 发现路径**：跨平台会得到不同目录，且目标要求固定路径；采用主目录下 `.config/sql-mcp/config.yaml` 作为默认值，并保留 `--config` 与 `SQL_MCP_CONFIG` 覆盖。
- **只依赖数据库只读账号或只读会话来限制写入**：只读账号无法表达“只允许这些表”的白名单，部分数据库与会话模式也不会阻止所有对象访问；把拒绝推迟到数据库执行阶段无法给出统一、可测试的拒绝语义，因此采用 SQL 守卫加只读会话的双层结构。
- **每种方言引入完整的 SQL 解析器**：完整解析器能覆盖更多语法，但会引入大型依赖和方言版本兼容负担；词法级守卫配合白名单引用提取覆盖目标语句集合，误拒的语句通过守卫测试迭代修正。真正的写保护由只读会话与数据库账号兜底，因此不采用完整解析器依赖。
- **启动时 ping 所有数据库并失败退出**：可以让配置错误更早暴露，但数据库的短暂不可用会使整个 MCP 服务不可用；DSN 语法仍在启动时校验，连接错误在对应工具调用时返回，因此不在启动时 ping。
- **使用 CGO 的 `mattn/go-sqlite3`**：需要 C 编译器且交叉编译复杂，因此选择纯 Go 的 `modernc.org/sqlite`。
- **错误文本统一替换为固定文案**：不会泄露任何配置值，但丢失定位查询问题的诊断信息；采用基于配置值的脱敏保留驱动错误语义，代价是较短的库名或用户名可能误伤错误文本中的普通词。
- **通过 HTTP 服务集中托管数据库配置**：可以让配置完全位于远端服务，但引入网络监听、认证、TLS 与多租户隔离需求；当前进程按参数选择 stdio/HTTP，配合操作系统权限满足场景，因此不把配置移到独立远端服务。
- **使用 JSON 或环境变量承载完整配置**：环境变量不适合列表型白名单且容易被进程环境读取，JSON 不支持注释与多行可读性；采用严格解析的 YAML 文件，并对未知字段报错。

## Consequences

- MCP 客户端和 agent 只能看到数据源别名与只读状态；工具 schema、调用参数、返回结果和错误文本中不出现驱动、DSN、主机、库名与白名单配置。
- 同一二进制支持 stdio、HTTP 与 CLI `exec`；三种入口共享 `sqlguard`、只读会话、白名单、超时、结果截断与错误脱敏实现。
- 两个 MCP 工具在两种传输上完全一致：`execute_sql` 与 `list_datasources`。
- 单个二进制即可连接 MySQL、PostgreSQL 与 SQLite，SQLite 无需 CGO；配置错误、未知字段与非法白名单在启动阶段直接失败并指明数据源。
- 默认配置路径减少启动参数；`--config` 与 `SQL_MCP_CONFIG` 仍可覆盖默认路径。
- HTTP 模式支持并发请求和客户端断开取消，但没有内置认证、TLS、会话管理与服务端推送；回环监听拒绝非回环 Host，所有监听地址校验同源 Origin，绑定非回环地址时端口访问者仍可使用所有已配置数据源，需要外部访问控制。
- 只读默认值使未显式开启写权限的数据源拒绝写入与 DDL；白名单覆盖查询、JOIN、写入与可解析 DDL 目标/来源的对象引用，但不提供列级或行级权限控制；配置表白名单时未识别目标对象的 DDL 按拒绝处理。
- 词法守卫面向常见 SQL 语法，可能拒绝合法但少见的方言语句；扩展语法支持需要同步在 `internal/sqlguard/guard_test.go` 增加用例。
- 错误脱敏会替换配置中的敏感值，短用户名或短库名可能造成错误文本过度替换。
- SQLite 单连接限制并发与吞吐；每个请求受 `timeout_seconds` 限制，不提供多语句事务脚本；stdio 模式按顺序处理请求，上下文取消会中断阻塞读取与当前执行。
- 查询结果受行数、单元格与总输出上限约束；需要精确总量时使用聚合查询。
- 自动化测试覆盖配置解析、SQL 守卫、错误脱敏、SQLite 执行、MCP stdio/HTTP 协议、默认配置路径与 CLI `exec`；MySQL 与 PostgreSQL 的连接及只读会话需要真实数据库环境验证。
- 配置文件仍位于服务进程中，MCP 与 CLI 输出不包含配置；共享主机上需要文件权限、独立进程或容器隔离，避免 agent 直接读取配置文件。
