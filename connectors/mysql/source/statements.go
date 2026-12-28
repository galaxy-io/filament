package mysql

import (
	"strings"
)

// statementTokens splits a statement as this server runs it. MariaDB also
// executes the text of its own comments, which open with M!.
func (f flavor) statementTokens(q string) []string {
	return tokenize(q, f == flavorMariaDB)
}

// statementTokens keeps quoted names and strings intact so their contents
// never match keywords. MySQL retains comments in binlog query events.
func statementTokens(q string) []string { return tokenize(q, false) }

// tokenize splits q, reading the text of M! comments too when mariadb is set.
func tokenize(q string, mariadb bool) []string {
	var tokens []string
	// executable says q is inside a comment the server runs, whose end is the
	// first */ outside a quoted name, a string or a comment nested in it.
	executable := false
	for q != "" {
		switch {
		case executable && strings.HasPrefix(q, "*/"):
			executable, q = false, q[2:]
		case q[0] <= ' ':
			q = q[1:]
		case q[0] == '#' || (strings.HasPrefix(q, "--") && len(q) > 2 && q[2] <= ' '):
			_, q, _ = strings.Cut(q, "\n")
		case strings.HasPrefix(q, "/*"):
			sql, ok := strings.CutPrefix(q[2:], "!")
			if !ok && mariadb {
				sql, ok = strings.CutPrefix(q[2:], "M!")
			}
			if ok {
				// Version comments can contain executable clauses.
				executable, q = true, strings.TrimLeft(sql, "0123456789")
				continue
			}
			_, q, _ = strings.Cut(q[2:], "*/")
		case q[0] == '\'' || q[0] == '"' || q[0] == '`':
			quote := q[0]
			i := 1
			for i < len(q) {
				c := q[i]
				i++
				if c == '\\' && quote != '`' && i < len(q) {
					i++
					continue
				}
				if c == quote {
					if i == len(q) || q[i] != quote {
						break
					}
					i++
				}
			}
			tokens = append(tokens, q[:i])
			q = q[i:]
		default:
			i := 0
			for i < len(q) && q[i] > ' ' && !strings.ContainsRune(".,;()/'\"`#-*=", rune(q[i])) {
				i++
			}
			i = max(1, i)
			tokens = append(tokens, q[:i])
			q = q[i:]
		}
	}
	return tokens
}

func startsWith(tokens []string, words ...string) bool {
	if len(tokens) < len(words) {
		return false
	}
	for i, w := range words {
		if !strings.EqualFold(tokens[i], w) {
			return false
		}
	}
	return true
}

// A CREATE TABLE ... SELECT logs this marker after the column list.
// The rows and XID that follow belong to the same transaction.
func createSelect(tokens []string) bool {
	if !startsWith(tokens, "CREATE", "TABLE") {
		return false
	}
	for i := range tokens {
		if startsWith(tokens[i:], ")", "START", "TRANSACTION") {
			return true
		}
	}
	return false
}

// errStatementChange refuses a change logged as the statement that made it,
// without the rows.
func (f flavor) errStatementChange() error {
	return f.errorf("statement-based change in the binlog without row events; set binlog_format to ROW in every writer session and resync from a new position")
}

// A writer can override binlog_format for its own session. Statement DML
// may touch several tables, so the default schema cannot rule it out. A stored
// function that writes is logged as the SELECT that called it.
func (f flavor) checkStatementFormat(tokens []string) error {
	if len(tokens) > 0 {
		switch strings.ToUpper(tokens[0]) {
		case "INSERT", "REPLACE", "UPDATE", "DELETE", "LOAD", "WITH", "CALL", "SELECT":
			return f.errStatementChange()
		}
	}
	return nil
}

func tableIdent(name string) string {
	if len(name) >= 2 && (name[0] == '`' || name[0] == '"') && name[len(name)-1] == name[0] {
		quote := name[:1]
		return strings.ReplaceAll(name[1:len(name)-1], quote+quote, quote)
	}
	return name
}

func statementTable(tokens []string, schema string) (rowless, []string) {
	if len(tokens) == 0 {
		return rowless{}, nil
	}
	if len(tokens) >= 3 && tokens[1] == "." {
		return rowless{db: tableIdent(tokens[0]), table: tableIdent(tokens[2])}, tokens[3:]
	}
	return rowless{db: schema, table: tableIdent(tokens[0])}, tokens[1:]
}

// withoutSetStatement drops MariaDB's SET STATEMENT var=value FOR prefix,
// which runs the statement after FOR.
func withoutSetStatement(tokens []string) []string {
	if !startsWith(tokens, "SET", "STATEMENT") {
		return tokens
	}
	depth := 0
	for i, t := range tokens {
		switch {
		case t == "(":
			depth++
		case t == ")":
			depth--
		case depth == 0 && strings.EqualFold(t, "FOR"):
			return tokens[i+1:]
		}
	}
	return tokens
}

// replacedTable returns the table CREATE OR REPLACE TABLE creates over, which
// MariaDB logs without the rows of the table it drops.
func replacedTable(tokens []string, schema string) []rowless {
	if !startsWith(tokens, "CREATE", "OR", "REPLACE", "TABLE") {
		return nil
	}
	tokens = tokens[4:]
	if startsWith(tokens, "IF", "NOT", "EXISTS") {
		tokens = tokens[3:]
	}
	t, _ := statementTable(tokens, schema)
	if t.table == "" {
		return nil
	}
	t.replaced = true
	return []rowless{t}
}

// droppedTables returns what DROP TABLE or DROP DATABASE removes. The binlog
// logs neither with the rows. A temporary table's rows were never captured.
func droppedTables(tokens []string, schema string) []rowless {
	if len(tokens) < 3 || !strings.EqualFold(tokens[0], "DROP") {
		return nil
	}
	kind, tokens := strings.ToUpper(tokens[1]), tokens[2:]
	if startsWith(tokens, "IF", "EXISTS") {
		tokens = tokens[2:]
	}
	switch kind {
	case "DATABASE", "SCHEMA":
		if len(tokens) == 0 {
			return nil
		}
		return []rowless{{db: tableIdent(tokens[0]), dropped: true, allTables: true}}
	case "TABLE", "TABLES":
		var dropped []rowless
		for len(tokens) > 0 {
			t, rest := statementTable(tokens, schema)
			t.dropped = true
			dropped = append(dropped, t)
			if len(rest) == 0 || rest[0] != "," {
				break
			}
			tokens = rest[1:]
		}
		return dropped
	}
	return nil
}

// rowlessTables returns both sides of an exchange and the affected table
// for operations that remove or replace rows without logging row images. An
// ALTER IGNORE TABLE may, and the statement does not say whether it did.
func rowlessTables(tokens []string, schema string) []rowless {
	if replaced := replacedTable(tokens, schema); replaced != nil {
		return replaced
	}
	if dropped := droppedTables(tokens, schema); dropped != nil {
		return dropped
	}
	if startsWith(tokens, "TRUNCATE") {
		tokens = tokens[1:]
		if startsWith(tokens, "TABLE") {
			tokens = tokens[1:]
		}
		t, _ := statementTable(tokens, schema)
		if t.table != "" {
			return []rowless{t}
		}
	}
	if !startsWith(tokens, "ALTER") {
		return nil
	}
	tokens = tokens[1:]
	ignore := false
	for startsWith(tokens, "ONLINE") || startsWith(tokens, "IGNORE") {
		ignore = ignore || startsWith(tokens, "IGNORE")
		tokens = tokens[1:]
	}
	if !startsWith(tokens, "TABLE") {
		return nil
	}
	tokens = tokens[1:]
	if startsWith(tokens, "IF", "EXISTS") {
		tokens = tokens[2:]
	}
	t, rest := statementTable(tokens, schema)
	t.partition = true
	for i := 0; i+1 < len(rest); i++ {
		// MariaDB's CONVERT moves a partition's rows out to a new table, or a
		// table's rows in as a partition.
		if startsWith(rest[i:], "CONVERT", "PARTITION") {
			return []rowless{t}
		}
		if startsWith(rest[i:], "CONVERT", "TABLE") {
			other, _ := statementTable(rest[i+2:], schema)
			other.partition = true
			return []rowless{t, other}
		}
		if !strings.EqualFold(rest[i+1], "PARTITION") {
			continue
		}
		switch strings.ToUpper(rest[i]) {
		case "DROP", "TRUNCATE", "DISCARD", "IMPORT":
			return []rowless{t}
		case "EXCHANGE":
			for j := i + 2; j < len(rest); j++ {
				if startsWith(rest[j:], "WITH", "TABLE") {
					other, _ := statementTable(rest[j+2:], schema)
					other.partition = true
					return []rowless{t, other}
				}
			}
			return []rowless{t}
		}
	}
	if ignore {
		// Many clauses can delete rows here, not only a new unique key. A
		// narrower type, another collation or a dropped column can make the
		// values of an existing key equal, so none is taken as safe.
		return []rowless{{db: t.db, table: t.table, ignored: true}}
	}
	return nil
}
