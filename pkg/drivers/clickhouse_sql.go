package drivers

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/rs/zerolog/log"
)

var (
	reCHCreateTableAs    = regexp.MustCompile(`(?is)^\s*create\s+table\s+([^\s(]+)\s+as\s+(.+)$`)
	reCHCreateUniquePKey = regexp.MustCompile(`(?is)^\s*create\s+unique\s+index\s+\S+_pkey\s+on\s+([^\s(]+)\s*\((.+)\)\s*$`)
	reCHCreateIndex      = regexp.MustCompile(`(?is)^\s*create\s+(?:unique\s+)?index\s+`)
	reCHDeleteAll        = regexp.MustCompile(`(?is)^\s*delete\s+from\s+([^\s;]+)\s+where\s+true\s*$`)
	reCHTruncateTable    = regexp.MustCompile(`(?is)^\s*truncate\s+table\s+([^\s;]+)\s*$`)
	reCHInsertInto       = regexp.MustCompile(`(?is)^(\s*insert\s+into\s+[^\s(]+(?:\s*\([^)]*\))?\s+)(\(.+\))\s*$`)
)

// splitClickHouseStatements splits a semicolon-delimited SQL script into
// individual non-empty statements, respecting single/double/backtick quotes and
// SQL comments (-- and /* ... */).
func splitClickHouseStatements(sqlScript string) []string {
	var stmts []string
	var cur strings.Builder

	inSingle := false
	inDouble := false
	inBacktick := false
	inLineComment := false
	inBlockComment := false

	n := len(sqlScript)
	for i := 0; i < n; i++ {
		ch := sqlScript[i]
		var next byte
		if i+1 < n {
			next = sqlScript[i+1]
		}

		if inLineComment {
			cur.WriteByte(ch)
			if ch == '\n' {
				inLineComment = false
			}
			continue
		}
		if inBlockComment {
			cur.WriteByte(ch)
			if ch == '*' && next == '/' {
				cur.WriteByte(next)
				i++
				inBlockComment = false
			}
			continue
		}
		if inSingle {
			cur.WriteByte(ch)
			if ch == '\\' && i+1 < n {
				cur.WriteByte(next)
				i++
				continue
			}
			if ch == '\'' {
				if next == '\'' {
					cur.WriteByte(next)
					i++
				} else {
					inSingle = false
				}
			}
			continue
		}
		if inDouble {
			cur.WriteByte(ch)
			if ch == '\\' && i+1 < n {
				cur.WriteByte(next)
				i++
				continue
			}
			if ch == '"' {
				if next == '"' {
					cur.WriteByte(next)
					i++
				} else {
					inDouble = false
				}
			}
			continue
		}
		if inBacktick {
			cur.WriteByte(ch)
			if ch == '`' {
				if next == '`' {
					cur.WriteByte(next)
					i++
				} else {
					inBacktick = false
				}
			}
			continue
		}

		if ch == '-' && next == '-' {
			cur.WriteByte(ch)
			cur.WriteByte(next)
			i++
			inLineComment = true
			continue
		}
		if ch == '/' && next == '*' {
			cur.WriteByte(ch)
			cur.WriteByte(next)
			i++
			inBlockComment = true
			continue
		}
		if ch == '\'' {
			inSingle = true
			cur.WriteByte(ch)
			continue
		}
		if ch == '"' {
			inDouble = true
			cur.WriteByte(ch)
			continue
		}
		if ch == '`' {
			inBacktick = true
			cur.WriteByte(ch)
			continue
		}

		if ch == ';' {
			if trimmed := strings.TrimSpace(cur.String()); trimmed != "" {
				stmts = append(stmts, trimmed)
			}
			cur.Reset()
			continue
		}

		cur.WriteByte(ch)
	}

	if trimmed := strings.TrimSpace(cur.String()); trimmed != "" {
		stmts = append(stmts, trimmed)
	}
	return stmts
}

// unwrapOuterParens removes a single matching pair of outer parentheses from s
// only if the opening '(' at index 0 matches the closing ')' at len(s)-1.
func unwrapOuterParens(s string) string {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) < 2 || trimmed[0] != '(' || trimmed[len(trimmed)-1] != ')' {
		return trimmed
	}

	depth := 0
	inSingle := false
	inDouble := false
	inBacktick := false
	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		if inSingle {
			if ch == '\\' && i+1 < len(trimmed) {
				i++
				continue
			}
			if ch == '\'' {
				if i+1 < len(trimmed) && trimmed[i+1] == '\'' {
					i++
				} else {
					inSingle = false
				}
			}
			continue
		}
		if inDouble {
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inBacktick {
			if ch == '`' {
				inBacktick = false
			}
			continue
		}
		switch ch {
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '`':
			inBacktick = true
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 && i < len(trimmed)-1 {
				// Opening paren closed before end, e.g. "(SELECT 1) UNION ALL (SELECT 2)"
				return trimmed
			}
		}
	}
	if depth == 0 {
		return strings.TrimSpace(trimmed[1 : len(trimmed)-1])
	}
	return trimmed
}

// prepareClickHouseStatements splits a multi-statement SQL string and adapts
// Teal's generated ANSI DDL/DML to ClickHouse syntax:
//   - Drops redundant `DELETE FROM <tbl> WHERE true` when paired with `TRUNCATE TABLE <tbl>`.
//   - Extracts `CREATE UNIQUE INDEX <name>_pkey ON <tbl> (<cols>)` into `ORDER BY (<cols>)`
//     on the accompanying `CREATE TABLE <tbl> AS (...)` statement.
//   - Adds `ENGINE = <defaultEngine> ORDER BY ...` to generated CTAS statements.
//   - Skips standalone ANSI `CREATE [UNIQUE] INDEX` statements (unsupported in ClickHouse).
//   - Unwraps outer parentheses around SELECT/WITH in `INSERT INTO <tbl> (<cols>) (SELECT ...)`.
func prepareClickHouseStatements(sqlScript string, defaultEngine string) []string {
	raw := splitClickHouseStatements(sqlScript)
	if len(raw) == 0 {
		return nil
	}

	// Collect any generated primary-key index columns and truncated tables in this batch.
	pkeyByTable := make(map[string]string)
	truncatedTables := make(map[string]bool)
	for _, stmt := range raw {
		if m := reCHCreateUniquePKey.FindStringSubmatch(stmt); m != nil {
			pkeyByTable[strings.ToLower(strings.TrimSpace(m[1]))] = strings.TrimSpace(m[2])
		}
		if m := reCHTruncateTable.FindStringSubmatch(stmt); m != nil {
			truncatedTables[strings.ToLower(strings.TrimSpace(m[1]))] = true
		}
	}

	result := make([]string, 0, len(raw))
	for _, stmt := range raw {
		// Skip redundant `delete from <tbl> where true` when `truncate table <tbl>` is in the batch.
		if m := reCHDeleteAll.FindStringSubmatch(stmt); m != nil {
			if truncatedTables[strings.ToLower(strings.TrimSpace(m[1]))] {
				continue
			}
		}

		// Skip standalone ANSI CREATE [UNIQUE] INDEX (primary keys are absorbed into ORDER BY).
		if reCHCreateIndex.MatchString(stmt) {
			if !reCHCreateUniquePKey.MatchString(stmt) {
				log.Warn().Str("sql", stmt).Msg("ClickHouse does not support standalone CREATE INDEX; skipping statement")
			}
			continue
		}

		// Adapt generated CTAS (`create table <tbl> as (<select>)`) to ClickHouse MergeTree DDL.
		if m := reCHCreateTableAs.FindStringSubmatch(stmt); m != nil {
			tableName := strings.TrimSpace(m[1])
			body := unwrapOuterParens(m[2])
			orderBy := "tuple()"
			if pkCols, ok := pkeyByTable[strings.ToLower(tableName)]; ok && pkCols != "" {
				orderBy = fmt.Sprintf("(%s)", pkCols)
			}
			rewritten := fmt.Sprintf("CREATE TABLE %s ENGINE = %s ORDER BY %s AS %s", tableName, defaultEngine, orderBy, body)
			result = append(result, rewritten)
			continue
		}

		// Adapt generated INSERT (`insert into <tbl> (<cols>) (<select>)`) by unwrapping outer parens.
		if m := reCHInsertInto.FindStringSubmatch(stmt); m != nil {
			unwrapped := unwrapOuterParens(m[2])
			upper := strings.ToUpper(strings.TrimSpace(unwrapped))
			if strings.HasPrefix(upper, "SELECT") || strings.HasPrefix(upper, "WITH") {
				result = append(result, m[1]+unwrapped)
				continue
			}
		}

		result = append(result, stmt)
	}

	return result
}
