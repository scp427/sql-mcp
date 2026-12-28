// Package sqlguard enforces read-only and allowlist policies on a single SQL
// statement. It is a lexical analyzer, not a full SQL parser: it understands
// comments, quoting and the table-reference positions of the three supported
// dialects well enough to reject statements before they reach the database.
package sqlguard

import (
	"fmt"
	"strings"
)

// Policy is the per-datasource SQL policy.
type Policy struct {
	ReadOnly       bool
	Database       string   // default database/schema used for unqualified references
	AllowDatabases []string // empty means unrestricted
	AllowTables    []string // table or schema.table; empty means unrestricted
}

// Result carries what the executor needs to know about an accepted statement.
type Result struct {
	// Query is true when the statement returns a result set.
	Query bool
}

// Rejection is returned when a statement violates the policy or cannot be
// analyzed safely.
type Rejection struct {
	Reason string
}

func (r *Rejection) Error() string {
	return "SQL rejected: " + r.Reason
}

func rejected(format string, args ...any) error {
	return &Rejection{Reason: fmt.Sprintf(format, args...)}
}

type tableRule struct {
	schema string
	table  string
}

// Checker is an immutable, compiled policy for one dialect.
type Checker struct {
	dialect     Dialect
	readOnly    bool
	database    string
	hasDbs      bool
	allowDbs    map[string]struct{}
	tableRules  []tableRule
	hasTableSet bool
}

// NewChecker validates the policy and compiles its allowlists. It fails loud
// on malformed policy values instead of silently ignoring them.
func NewChecker(d Dialect, p Policy) (*Checker, error) {
	switch d {
	case MySQL, Postgres, SQLite:
	default:
		return nil, fmt.Errorf("unsupported SQL dialect %q", d)
	}
	c := &Checker{
		dialect:  d,
		readOnly: p.ReadOnly,
		database: strings.TrimSpace(p.Database),
	}

	if len(p.AllowDatabases) > 0 {
		c.allowDbs = make(map[string]struct{}, len(p.AllowDatabases))
		c.hasDbs = true
		for _, raw := range p.AllowDatabases {
			db := strings.TrimSpace(raw)
			if db == "" {
				return nil, fmt.Errorf("allow_databases contains an empty name")
			}
			if strings.Contains(db, ".") {
				return nil, fmt.Errorf("allow_databases entry %q must be a single database/schema name", db)
			}
			c.allowDbs[db] = struct{}{}
		}
		if c.database != "" {
			if _, ok := c.allowDbs[c.database]; !ok {
				return nil, fmt.Errorf("database %q is not listed in allow_databases", c.database)
			}
		}
	}

	if len(p.AllowTables) > 0 {
		c.hasTableSet = true
		for _, raw := range p.AllowTables {
			entry := strings.TrimSpace(raw)
			if entry == "" {
				return nil, fmt.Errorf("allow_tables contains an empty name")
			}
			parts := strings.Split(entry, ".")
			if len(parts) > 2 {
				return nil, fmt.Errorf("allow_tables entry %q must be a table or schema.table name", entry)
			}
			rule := tableRule{}
			if len(parts) == 1 {
				rule.table = strings.TrimSpace(parts[0])
				if rule.table == "" {
					return nil, fmt.Errorf("allow_tables entry %q has an empty table name", entry)
				}
			} else {
				rule.schema = strings.TrimSpace(parts[0])
				rule.table = strings.TrimSpace(parts[1])
				if rule.schema == "" || rule.table == "" {
					return nil, fmt.Errorf("allow_tables entry %q must have non-empty schema and table names", entry)
				}
			}
			c.tableRules = append(c.tableRules, rule)
		}
	}

	return c, nil
}

// Inspect validates one SQL statement against the policy.
func (c *Checker) Inspect(sql string) (Result, error) {
	toks, err := tokenize(c.dialect, sql)
	if err != nil {
		return Result{}, rejected("%s", err.Error())
	}

	// Exactly one optional trailing semicolon is allowed.
	for i, t := range toks {
		if !t.isPunct(";") {
			continue
		}
		if i != len(toks)-1 {
			return Result{}, rejected("only one statement per call is allowed")
		}
		toks = toks[:i]
		break
	}
	if len(toks) == 0 {
		return Result{}, rejected("empty SQL statement")
	}

	firstIdx, first, err := firstKeyword(toks)
	if err != nil {
		return Result{}, err
	}

	a := newAnalysis(c, toks)

	if c.readOnly {
		if err := a.checkReadOnly(firstIdx, first); err != nil {
			return Result{}, err
		}
	}

	a.extract(firstIdx, first)
	if a.err != nil {
		return Result{}, a.err
	}

	return Result{Query: a.isQuery(firstIdx, first)}, nil
}

func firstKeyword(toks []token) (int, string, error) {
	i := 0
	for i < len(toks) && toks[i].isPunct("(") {
		i++
	}
	if i >= len(toks) {
		return 0, "", rejected("empty SQL statement")
	}
	if toks[i].kind != tokWord {
		return 0, "", rejected("statement must start with a SQL keyword")
	}
	return i, strings.ToUpper(toks[i].text), nil
}

// writeKeywords may not appear anywhere in a read-only WITH or EXPLAIN target.
var writeKeywords = map[string]bool{
	"INSERT": true, "UPDATE": true, "DELETE": true, "MERGE": true, "REPLACE": true,
	"CREATE": true, "DROP": true, "ALTER": true, "TRUNCATE": true, "RENAME": true,
	"GRANT": true, "REVOKE": true, "COPY": true, "CALL": true, "EXECUTE": true,
	"EXEC": true, "DO": true, "SET": true, "INTO": true, "VACUUM": true,
	"REINDEX": true, "ATTACH": true, "DETACH": true, "PRAGMA": true, "LOAD": true,
	"IMPORT": true, "PREPARE": true, "DEALLOCATE": true, "DISCARD": true,
	"CHECKPOINT": true, "REFRESH": true, "LOCK": true, "SECURITY": true,
	"COMMENT": true, "CLUSTER": true, "REPAIR": true, "OPTIMIZE": true,
	"USE": true, "ANALYZE": true,
}

// explainForbidden is writeKeywords minus EXPLAIN modifiers whose only effect
// is to run the already-inspected statement.
var explainForbidden = func() map[string]bool {
	m := make(map[string]bool, len(writeKeywords))
	for k, v := range writeKeywords {
		m[k] = v
	}
	delete(m, "ANALYZE")
	return m
}()

var selectForbidden = map[string]bool{"INTO": true}

func (a *analysis) checkReadOnly(firstIdx int, first string) error {
	switch first {
	case "SELECT":
		return a.scanForbidden(selectForbidden)
	case "WITH":
		if main := a.mainKeywordAfterWith(firstIdx); main != "SELECT" {
			return rejected("read-only mode allows WITH only for SELECT statements")
		}
		return a.scanForbidden(writeKeywords)
	case "EXPLAIN":
		return a.scanForbidden(explainForbidden)
	case "SHOW", "DESCRIBE", "DESC":
		return nil
	default:
		return rejected("read-only mode allows only SELECT, SHOW, DESCRIBE and EXPLAIN")
	}
}

func (a *analysis) scanForbidden(set map[string]bool) error {
	for _, t := range a.toks {
		if t.kind != tokWord {
			continue
		}
		if set[strings.ToUpper(t.text)] {
			return rejected("read-only mode does not allow %s", strings.ToUpper(t.text))
		}
	}
	return nil
}

type pathSeg struct {
	name string
	pos  int
}

type span struct {
	start int
	end   int
}

type analysis struct {
	checker  *Checker
	toks     []token
	match    []int // matching paren index, -1 when unmatched
	topOpen  []int // innermost open paren containing the token, -1 at root
	scopeEnd []int // closing index of enclosing paren scope, len(toks) at root
	depth    []int // paren depth: number of enclosing open parens for regular tokens
	cteSpans map[string][]span
	sawRef   bool
	sawDB    bool
	err      error
}

func newAnalysis(c *Checker, toks []token) *analysis {
	a := &analysis{checker: c, toks: toks}
	a.buildParens()
	a.cteSpans = a.collectCTEVisibility()
	return a
}

func (a *analysis) buildParens() {
	n := len(a.toks)
	a.match = make([]int, n)
	a.topOpen = make([]int, n)
	a.scopeEnd = make([]int, n)
	a.depth = make([]int, n)
	for i := range a.match {
		a.match[i] = -1
		a.topOpen[i] = -1
	}
	var stack []int
	for i, t := range a.toks {
		if t.isPunct("(") {
			a.depth[i] = len(stack)
			if len(stack) > 0 {
				a.topOpen[i] = stack[len(stack)-1]
			}
			stack = append(stack, i)
			continue
		}
		if t.isPunct(")") {
			if len(stack) > 0 {
				open := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				a.match[open] = i
				a.match[i] = open
				a.topOpen[i] = open
				a.depth[i] = len(stack) + 1
			} else {
				a.depth[i] = 0
			}
			continue
		}
		a.depth[i] = len(stack)
		if len(stack) > 0 {
			a.topOpen[i] = stack[len(stack)-1]
		}
	}
	for i := range a.toks {
		if a.topOpen[i] >= 0 && a.match[a.topOpen[i]] >= 0 {
			a.scopeEnd[i] = a.match[a.topOpen[i]]
		} else {
			a.scopeEnd[i] = n
		}
	}
}

// collectCTEVisibility computes, for every CTE name, the token ranges where
// that name resolves to the CTE rather than a real table.
func (a *analysis) collectCTEVisibility() map[string][]span {
	vis := make(map[string][]span)
	add := func(name string, start, end int) {
		if name == "" || start >= end {
			return
		}
		vis[name] = append(vis[name], span{start: start, end: end})
	}
	toks := a.toks
	n := len(toks)

	for w, t := range toks {
		if !t.isWord("WITH") {
			continue
		}
		j := w + 1
		recursive := false
		if j < n && toks[j].isWord("RECURSIVE") {
			recursive = true
			j++
		}
		type cteDef struct {
			name      string
			bodyStart int
			bodyEnd   int
		}
		var defs []cteDef
		ok := true
		for {
			if j >= n {
				ok = false
				break
			}
			name, isIdent := toks[j].ident()
			if !isIdent {
				ok = false
				break
			}
			j++
			if j < n && toks[j].isPunct("(") {
				closeIdx := a.match[j]
				if closeIdx < 0 {
					ok = false
					break
				}
				j = closeIdx + 1
			}
			if j >= n || !toks[j].isWord("AS") {
				ok = false
				break
			}
			j++
			if j+1 < n && toks[j].isWord("NOT") && toks[j+1].isWord("MATERIALIZED") {
				j += 2
			} else if j < n && toks[j].isWord("MATERIALIZED") {
				j++
			}
			if j >= n || !toks[j].isPunct("(") {
				ok = false
				break
			}
			bodyStart := j
			bodyEnd := a.match[j]
			if bodyEnd < 0 {
				ok = false
				break
			}
			defs = append(defs, cteDef{name: name, bodyStart: bodyStart, bodyEnd: bodyEnd})
			j = bodyEnd + 1
			if j < n && toks[j].isPunct(",") {
				j++
				continue
			}
			break
		}
		if !ok || len(defs) == 0 {
			continue
		}
		end := a.scopeEnd[w]
		mainStart := j
		for idx, def := range defs {
			// Visible in the main statement and all later CTE bodies.
			add(def.name, mainStart, end)
			for k := idx + 1; k < len(defs); k++ {
				add(def.name, defs[k].bodyStart, defs[k].bodyEnd+1)
			}
			// A recursive CTE is also visible in its own body.
			if recursive {
				add(def.name, def.bodyStart, def.bodyEnd+1)
			}
		}
	}
	return vis
}

func (a *analysis) isCTEVisible(name string, pos int) bool {
	for _, s := range a.cteSpans[name] {
		if pos >= s.start && pos < s.end {
			return true
		}
	}
	return false
}

func (a *analysis) failf(format string, args ...any) {
	if a.err == nil {
		a.err = rejected(format, args...)
	}
}

func (a *analysis) mainKeywordAfterWith(withIdx int) string {
	base := a.depth[withIdx]
	for j := withIdx + 1; j < len(a.toks); j++ {
		if a.depth[j] != base {
			continue
		}
		t := a.toks[j]
		if t.kind != tokWord {
			continue
		}
		switch strings.ToUpper(t.text) {
		case "SELECT", "INSERT", "UPDATE", "DELETE", "MERGE", "REPLACE", "TABLE", "VALUES":
			return strings.ToUpper(t.text)
		}
	}
	return ""
}

func (a *analysis) hasWord(w string) bool {
	for _, t := range a.toks {
		if t.isWord(w) {
			return true
		}
	}
	return false
}

func (a *analysis) isQuery(firstIdx int, first string) bool {
	switch first {
	case "SELECT", "SHOW", "DESCRIBE", "DESC", "EXPLAIN":
		return true
	case "WITH":
		switch a.mainKeywordAfterWith(firstIdx) {
		case "SELECT", "VALUES", "TABLE":
			return true
		case "INSERT", "UPDATE", "DELETE", "REPLACE", "MERGE":
			return a.hasWord("RETURNING")
		default:
			return false
		}
	case "VALUES", "TABLE":
		return true
	case "INSERT", "UPDATE", "DELETE", "REPLACE", "MERGE":
		return a.hasWord("RETURNING")
	default:
		return false
	}
}

func (a *analysis) checkRef(schema, table string) {
	a.sawRef = true
	c := a.checker
	effective := schema
	if effective == "" {
		effective = c.database
	}
	if c.hasTableSet {
		allowed := false
		for _, r := range c.tableRules {
			if r.table != table {
				continue
			}
			if r.schema == "" || r.schema == effective {
				allowed = true
				break
			}
		}
		if !allowed {
			if schema != "" {
				a.failf("table %q is not allowed by allow_tables", schema+"."+table)
			} else {
				a.failf("table %q is not allowed by allow_tables", table)
			}
			return
		}
	}
	if c.hasDbs {
		if effective == "" {
			a.failf("table %q has no database/schema qualifier and no default database is configured", table)
			return
		}
		if _, ok := c.allowDbs[effective]; !ok {
			a.failf("database/schema %q is not allowed by allow_databases", effective)
		}
	}
}

func (a *analysis) checkDatabase(name string) {
	a.sawDB = true
	c := a.checker
	if !c.hasDbs {
		return
	}
	if name == "" {
		name = c.database
	}
	if name == "" {
		a.failf("no database/schema is specified and no default database is configured")
		return
	}
	if _, ok := c.allowDbs[name]; !ok {
		a.failf("database/schema %q is not allowed by allow_databases", name)
	}
}

func (a *analysis) parsePath(start int) ([]pathSeg, int, bool) {
	toks := a.toks
	n := len(toks)
	if start >= n {
		return nil, start, false
	}
	name, ok := toks[start].ident()
	if !ok {
		return nil, start, false
	}
	segs := []pathSeg{{name: name, pos: start}}
	j := start + 1
	for j+1 < n && toks[j].isPunct(".") {
		nm, ok := toks[j+1].ident()
		if !ok {
			break
		}
		segs = append(segs, pathSeg{name: nm, pos: j + 1})
		j += 2
	}
	return segs, j, true
}

func (a *analysis) parseRefAt(start int, allowFunc bool) (int, bool) {
	return a.parseRefAtWithCTE(start, allowFunc, true)
}

func (a *analysis) parseRefAtWithCTE(start int, allowFunc, allowCTE bool) (int, bool) {
	segs, next, ok := a.parsePath(start)
	if !ok {
		return start, false
	}
	if allowFunc && next < len(a.toks) && a.toks[next].isPunct("(") {
		// Table function such as generate_series(...) or unnest(...).
		return next, true
	}
	if len(segs) > 2 {
		a.failf("qualified name with more than two parts is not supported")
		return next, true
	}
	table := segs[len(segs)-1].name
	schema := ""
	if len(segs) == 2 {
		schema = segs[0].name
	}
	if allowCTE && len(segs) == 1 && a.isCTEVisible(table, segs[0].pos) {
		return next, true
	}
	a.checkRef(schema, table)
	return next, true
}

func (a *analysis) isSpecialFrom(idx int) bool {
	open := a.topOpen[idx]
	if open <= 0 {
		return false
	}
	prev := a.toks[open-1]
	if prev.kind != tokWord {
		return false
	}
	switch strings.ToUpper(prev.text) {
	case "EXTRACT", "TRIM", "SUBSTRING", "POSITION", "OVERLAY":
		return true
	}
	return false
}

var fromTerminators = map[string]bool{
	"WHERE": true, "GROUP": true, "ORDER": true, "HAVING": true, "LIMIT": true,
	"OFFSET": true, "FETCH": true, "UNION": true, "INTERSECT": true, "EXCEPT": true,
	"MINUS": true, "WINDOW": true, "RETURNING": true, "FOR": true, "USING": true,
	"INTO": true, "PROCEDURE": true, "SET": true, "QUALIFY": true,
}

var joinModifiers = map[string]bool{"LATERAL": true, "ONLY": true}

var insertModifiers = map[string]bool{
	"LOW_PRIORITY": true, "DELAYED": true, "HIGH_PRIORITY": true, "IGNORE": true,
	"OR": true, "INTO": true, "ABORT": true, "FAIL": true, "ROLLBACK": true,
}

func (a *analysis) extract(firstIdx int, first string) {
	toks := a.toks
	n := len(toks)
	baseFirst := a.depth[firstIdx]

	if first == "SHOW" {
		a.extractShow(firstIdx)
		return
	}
	if first == "DESCRIBE" || first == "DESC" {
		a.extractDescribe(firstIdx)
	}

	switch first {
	case "INSERT", "REPLACE":
		j := firstIdx + 1
		for j < n && toks[j].kind == tokWord && insertModifiers[strings.ToUpper(toks[j].text)] {
			j++
		}
		a.parseRefAtWithCTE(j, false, false)
	case "TRUNCATE":
		j := firstIdx + 1
		if j < n && toks[j].isWord("TABLE") {
			// handled by the TABLE trigger below
		} else {
			if j < n && toks[j].isWord("ONLY") {
				j++
			}
			a.parseRefAtWithCTE(j, false, false)
		}
	case "COPY":
		j := firstIdx + 1
		if j < n && toks[j].isPunct("(") {
			// COPY (SELECT ...): only the inner statement is inspected.
		} else {
			a.parseRefAtWithCTE(j, false, false)
		}
	case "USE":
		if segs, _, ok := a.parsePath(firstIdx + 1); ok {
			a.checkDatabase(segs[len(segs)-1].name)
		}
	case "HANDLER":
		a.parseRefAtWithCTE(firstIdx+1, false, false)
	}

	copyStmt := first == "COPY"
	alterStmt := first == "ALTER"
	renameStmt := first == "RENAME"
	indexStmt := first == "CREATE" || first == "DROP"
	viewStmt := first == "CREATE" || first == "ALTER" || first == "DROP" || first == "REFRESH"
	seenIndex := false
	triggerStmt := false

	for i, t := range toks {
		if t.kind != tokWord {
			continue
		}
		up := strings.ToUpper(t.text)
		if indexStmt && up == "INDEX" && a.depth[i] == baseFirst {
			seenIndex = true
			continue
		}
		switch up {
		case "VIEW":
			if viewStmt && a.depth[i] == baseFirst {
				j := i + 1
				for j < n && toks[j].kind == tokWord {
					switch strings.ToUpper(toks[j].text) {
					case "CONCURRENTLY", "IF", "NOT", "EXISTS":
						j++
						continue
					}
					break
				}
				a.parseRefAtWithCTE(j, false, false)
			}
		case "TRIGGER":
			if (first == "CREATE" || first == "DROP" || first == "ALTER") && a.depth[i] == baseFirst {
				triggerStmt = true
			}
		case "FROM":
			if a.isSpecialFrom(i) {
				continue
			}
			if copyStmt && a.depth[i] == baseFirst {
				continue
			}
			allowCTE := !a.hasDeleteKeywordBefore(i)
			a.extractFromListWithCTE(i, allowCTE)
		case "JOIN":
			j := i + 1
			for j < n && toks[j].kind == tokWord && joinModifiers[strings.ToUpper(toks[j].text)] {
				j++
			}
			a.parseRefAt(j, true)
		case "INTO":
			j := i + 1
			if j < n && toks[j].kind == tokWord {
				w := strings.ToUpper(toks[j].text)
				if w == "OUTFILE" || w == "DUMPFILE" || w == "PROGRAM" {
					continue
				}
			}
			a.parseRefAtWithCTE(j, false, false)
		case "UPDATE":
			if triggerStmt {
				continue
			}
			if i > 0 && toks[i-1].kind == tokWord {
				switch strings.ToUpper(toks[i-1].text) {
				case "FOR", "KEY", "DO", "ON":
					continue
				}
			}
			a.extractUpdateList(i)
		case "TABLE":
			a.extractTableList(i, renameStmt, first == "TABLE" || first == "WITH")
		case "USING":
			if seenIndex {
				continue
			}
			if i+1 < n && toks[i+1].isPunct("(") {
				continue
			}
			a.parseRefAt(i+1, true)
		case "REFERENCES":
			a.parseRefAtWithCTE(i+1, false, false)
		case "LIKE":
			if first == "CREATE" && a.isLikeTarget(i) {
				a.parseRefAtWithCTE(i+1, false, false)
			}
		case "RENAME":
			if alterStmt && i+1 < n && (toks[i+1].isWord("TO") || toks[i+1].isWord("AS")) {
				a.parseRefAtWithCTE(i+2, false, false)
			}
		case "ON":
			if seenIndex || triggerStmt {
				a.parseRefAtWithCTE(i+1, false, false)
			}
		case "DATABASE", "SCHEMA":
			if (first == "CREATE" || first == "DROP" || first == "ALTER") && a.depth[i] == baseFirst {
				j := i + 1
				for j < n && toks[j].kind == tokWord {
					w := strings.ToUpper(toks[j].text)
					if w == "IF" || w == "NOT" || w == "EXISTS" {
						j++
						continue
					}
					break
				}
				if segs, _, ok := a.parsePath(j); ok {
					a.checkDatabase(segs[len(segs)-1].name)
				}
			}
		}
	}

	if a.err == nil && a.checker.hasTableSet && (first == "CREATE" || first == "ALTER" || first == "DROP") && !a.sawRef && !a.sawDB {
		a.failf("statement is not supported by allow_tables inspection")
	}

	if first == "EXPLAIN" {
		if target := a.explainTarget(firstIdx); target >= 0 && target < n {
			if _, ok := toks[target].ident(); ok && !isStatementKeyword(toks[target]) {
				a.parseRefAt(target, false)
			}
		}
	}
}

// explainTarget returns the index of the statement or table that EXPLAIN
// applies to, skipping dialect-specific options.
func (a *analysis) explainTarget(idx int) int {
	toks := a.toks
	n := len(toks)
	j := idx + 1
	for j < n {
		t := toks[j]
		if t.isPunct("(") {
			if closeIdx := a.match[j]; closeIdx > j {
				j = closeIdx + 1
				continue
			}
			return j
		}
		if t.kind != tokWord {
			return j
		}
		switch strings.ToUpper(t.text) {
		case "ANALYZE", "ANALYSE", "EXTENDED", "PARTITIONS", "VERBOSE":
			j++
			continue
		case "QUERY":
			if j+1 < n && toks[j+1].isWord("PLAN") {
				j += 2
				continue
			}
			return j
		case "FORMAT":
			j++
			if j < n && toks[j].isPunct("=") {
				j++
			}
			if j < n {
				j++
			}
			continue
		case "PLAN":
			j++
			continue
		default:
			return j
		}
	}
	return -1
}

func isStatementKeyword(t token) bool {
	if t.kind != tokWord {
		return false
	}
	switch strings.ToUpper(t.text) {
	case "SELECT", "WITH", "VALUES", "TABLE", "INSERT", "UPDATE", "DELETE",
		"MERGE", "REPLACE", "CREATE", "DROP", "ALTER", "TRUNCATE", "SHOW",
		"DESCRIBE", "DESC", "EXPLAIN", "PRAGMA", "ANALYZE", "VACUUM",
		"ATTACH", "DETACH", "USE", "SET", "CALL", "DO", "COPY", "GRANT",
		"REVOKE", "BEGIN", "COMMIT", "ROLLBACK", "FOR", "CONNECTION":
		return true
	}
	return false
}

func (a *analysis) extractDescribe(idx int) {
	toks := a.toks
	n := len(toks)
	j := idx + 1
	if j >= n {
		return
	}
	if toks[j].kind == tokWord {
		switch strings.ToUpper(toks[j].text) {
		case "SELECT", "WITH", "INSERT", "UPDATE", "DELETE", "REPLACE", "FORMAT", "ANALYZE":
			return // EXPLAIN-style form; generic extraction inspects the target
		}
	}
	a.parseRefAt(j, false)
}

func (a *analysis) extractShow(idx int) {
	toks := a.toks
	n := len(toks)
	base := a.depth[idx]
	j := idx + 1
	for j < n && toks[j].kind == tokWord {
		switch strings.ToUpper(toks[j].text) {
		case "FULL", "GLOBAL", "SESSION", "LOCAL", "EXTENDED", "PERSIST", "PERSIST_ONLY", "COUNT":
			j++
			continue
		}
		break
	}
	if j >= n || toks[j].kind != tokWord {
		return
	}
	switch strings.ToUpper(toks[j].text) {
	case "TABLES", "TABLE":
		a.showDatabaseRef(j+1, base)
	case "DATABASES", "SCHEMAS":
		// Listing database names does not reference a specific database.
	case "CREATE":
		if j+1 < n && toks[j+1].kind == tokWord {
			obj := strings.ToUpper(toks[j+1].text)
			switch obj {
			case "TABLE", "VIEW", "TRIGGER":
				a.parseRefAt(j+2, false)
			}
		}
	case "COLUMNS", "FIELDS", "INDEX", "INDEXES", "KEYS":
		var pos int = -1
		for k := j + 1; k < n; k++ {
			if a.depth[k] == base && (toks[k].isWord("FROM") || toks[k].isWord("IN")) {
				pos = k
				break
			}
		}
		if pos < 0 {
			return
		}
		next, ok := a.parseRefAt(pos+1, false)
		if !ok {
			return
		}
		// Optional second FROM/IN names the database.
		for k := next; k < n; k++ {
			if a.depth[k] == base && (toks[k].isWord("FROM") || toks[k].isWord("IN")) {
				if segs, _, ok := a.parsePath(k + 1); ok {
					a.checkDatabase(segs[len(segs)-1].name)
				}
				break
			}
		}
	case "TRIGGERS", "EVENTS", "OPEN", "PROCEDURE", "FUNCTION":
		a.showDatabaseRef(j+1, base)
	}
}

func (a *analysis) showDatabaseRef(start, base int) {
	toks := a.toks
	n := len(toks)
	pos := -1
	for k := start; k < n; k++ {
		if a.depth[k] == base && (toks[k].isWord("FROM") || toks[k].isWord("IN")) {
			pos = k
			break
		}
	}
	if pos < 0 {
		if len(a.checker.allowDbs) > 0 {
			a.checkDatabase("")
		}
		return
	}
	if segs, _, ok := a.parsePath(pos + 1); ok {
		a.checkDatabase(segs[len(segs)-1].name)
	}
}

func (a *analysis) hasDeleteKeywordBefore(idx int) bool {
	base := a.depth[idx]
	for k := idx - 1; k >= 0; k-- {
		if a.depth[k] != base {
			continue
		}
		t := a.toks[k]
		if t.kind != tokWord {
			continue
		}
		switch strings.ToUpper(t.text) {
		case "DELETE":
			return true
		case "SELECT", "INSERT", "UPDATE", "REPLACE", "MERGE", "VALUES", "TABLE":
			return false
		}
	}
	return false
}

func (a *analysis) isLikeTarget(idx int) bool {
	switch a.depth[idx] {
	case 0:
		return true
	case 1:
		if idx == 0 {
			return false
		}
		prev := a.toks[idx-1]
		return prev.isPunct("(") || prev.isPunct(",")
	default:
		return false
	}
}

func (a *analysis) extractUpdateList(idx int) {
	toks := a.toks
	n := len(toks)
	base := a.depth[idx]
	j := idx + 1
	for j < n && toks[j].kind == tokWord {
		switch strings.ToUpper(toks[j].text) {
		case "LOW_PRIORITY", "IGNORE", "ONLY":
			j++
			continue
		}
		break
	}
	next, ok := a.parseRefAtWithCTE(j, false, false)
	if !ok {
		return
	}
	j = next
	for j < n {
		t := toks[j]
		if t.isPunct(")") {
			return
		}
		if a.depth[j] == base {
			if t.isPunct(",") {
				j++
				next, ok := a.parseRefAtWithCTE(j, false, false)
				if ok {
					j = next
					continue
				}
				j++
				continue
			}
			if t.kind == tokWord {
				switch strings.ToUpper(t.text) {
				case "SET", "WHERE", "RETURNING", "ORDER", "LIMIT", "FROM":
					return
				}
			}
		}
		j++
	}
}

func (a *analysis) extractTableList(idx int, renameStmt, allowCTE bool) {
	toks := a.toks
	n := len(toks)
	j := idx + 1
	for j < n && toks[j].kind == tokWord {
		switch strings.ToUpper(toks[j].text) {
		case "IF", "NOT", "EXISTS", "ONLY":
			j++
			continue
		}
		break
	}
	for j < n {
		next, ok := a.parseRefAtWithCTE(j, false, allowCTE)
		if !ok {
			return
		}
		j = next
		if j < n && toks[j].isPunct(",") {
			j++
			continue
		}
		if renameStmt && j < n && toks[j].isWord("TO") {
			j++
			continue
		}
		return
	}
}

func (a *analysis) parseFromItem(j int, allowCTE bool) int {
	toks := a.toks
	n := len(toks)
	for j < n {
		if toks[j].kind == tokWord && joinModifiers[strings.ToUpper(toks[j].text)] {
			if toks[j].isWord("ONLY") {
				j++
				if j < n && toks[j].isPunct("(") {
					closeIdx := a.match[j]
					if closeIdx > j {
						a.parseRefAt(j+1, false)
						return closeIdx + 1
					}
				}
				continue
			}
			j++
			continue
		}
		break
	}
	if j < n && toks[j].isPunct("(") {
		return j
	}
	if next, ok := a.parseRefAtWithCTE(j, true, allowCTE); ok {
		return next
	}
	return j
}

func (a *analysis) extractFromListWithCTE(idx int, allowCTE bool) {
	toks := a.toks
	n := len(toks)
	base := a.depth[idx]
	j := idx + 1
	for {
		j = a.parseFromItem(j, allowCTE)
		nextItem := false
		for j < n {
			t := toks[j]
			if t.isPunct("(") {
				j++
				continue
			}
			if t.isPunct(")") {
				if a.depth[j] <= base {
					return
				}
				j++
				continue
			}
			if a.depth[j] == base {
				if t.isPunct(",") {
					j++
					nextItem = true
					break
				}
				if t.kind == tokWord && fromTerminators[strings.ToUpper(t.text)] {
					return
				}
			}
			j++
		}
		if !nextItem {
			return
		}
	}
}
