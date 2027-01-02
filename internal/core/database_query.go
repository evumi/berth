package core

import (
	"errors"
	"strings"
	"unicode"
)

const DatabaseQueryMaxRows = 200
const DatabaseQueryMaxSQL = 32 << 10

// DatabaseQueryResult is the bounded SQL result exchanged by the agent and panel.
type DatabaseQueryResult struct {
	PreviewReset bool        `json:"preview_reset,omitempty"`
	Columns      []string    `json:"columns"`
	Rows         [][]*string `json:"rows"`
	AffectedRows int64       `json:"affected_rows"`
	Truncated    bool        `json:"truncated"`
	DurationMS   int64       `json:"duration_ms"`
	Mode         string      `json:"mode"`
}

// Words a read query may place before "(": pure functions, plus reserved
// keywords that open groups or subqueries and cannot be unquoted function names.
// Read-only transactions/tokens still enforce the read boundary; this list keeps
// side-effecting, administrative and file/network functions out of the subset.
var readCallAllowed = map[string]bool{
	// Aggregates.
	"COUNT": true, "SUM": true, "AVG": true, "MIN": true, "MAX": true, "STRING_AGG": true, "ARRAY_AGG": true,
	"JSON_AGG": true, "JSONB_AGG": true, "JSON_OBJECT_AGG": true, "JSONB_OBJECT_AGG": true,
	"BOOL_AND": true, "BOOL_OR": true, "EVERY": true, "GROUP_CONCAT": true, "JSON_GROUP_ARRAY": true, "JSON_GROUP_OBJECT": true,
	// Strings and conversion.
	"COALESCE": true, "NULLIF": true, "CAST": true, "CONVERT": true, "IFNULL": true, "IF": true, "IIF": true,
	"LOWER": true, "UPPER": true, "LENGTH": true,
	"CHAR_LENGTH": true, "ABS": true, "ROUND": true, "TRIM": true, "SUBSTRING": true, "SUBSTR": true, "REPLACE": true,
	"CONCAT": true, "CONCAT_WS": true, "LEFT": true, "RIGHT": true, "LPAD": true, "RPAD": true, "REPEAT": true,
	"REVERSE": true, "SPLIT_PART": true, "STRPOS": true, "OVERLAY": true, "TRANSLATE": true, "INITCAP": true,
	"FORMAT": true, "CHR": true, "ASCII": true, "MD5": true, "SHA1": true, "SHA2": true, "ENCODE": true, "DECODE": true,
	"REGEXP_REPLACE": true, "REGEXP_SUBSTR": true, "REGEXP_INSTR": true, "LOCATE": true, "INSTR": true,
	"SUBSTRING_INDEX": true, "PRINTF": true, "CHAR": true, "UNICODE": true, "HEX": true, "QUOTE": true, "TYPEOF": true,
	// Numeric.
	"CEIL": true, "CEILING": true, "FLOOR": true, "POWER": true, "POW": true, "SQRT": true, "EXP": true,
	"LN": true, "LOG": true, "LOG2": true, "LOG10": true, "MOD": true, "SIGN": true, "TRUNC": true, "TRUNCATE": true,
	"DEGREES": true, "RADIANS": true, "PI": true, "GREATEST": true, "LEAST": true, "RAND": true, "RANDOM": true,
	// Date/time.
	"NOW": true, "DATE_TRUNC": true, "DATE_PART": true, "EXTRACT": true, "DATE_FORMAT": true, "STR_TO_DATE": true,
	"TO_CHAR": true, "TO_DATE": true, "TO_TIMESTAMP": true, "AGE": true, "MAKE_DATE": true, "MAKE_TIMESTAMP": true,
	"MAKE_TIME": true, "DATE_ADD": true, "DATE_SUB": true, "DATEDIFF": true, "TIMESTAMPDIFF": true,
	"TIMESTAMPADD": true, "UNIX_TIMESTAMP": true, "FROM_UNIXTIME": true, "CURDATE": true, "CURTIME": true,
	"UTC_TIMESTAMP": true, "CONVERT_TZ": true, "DATE": true, "TIME": true, "DATETIME": true, "JULIANDAY": true,
	"STRFTIME": true, "INTERVAL": true,
	// JSON.
	"JSON_BUILD_OBJECT": true, "JSONB_BUILD_OBJECT": true, "JSON_BUILD_ARRAY": true, "JSONB_BUILD_ARRAY": true,
	"JSON_ARRAY_ELEMENTS": true, "JSONB_ARRAY_ELEMENTS": true, "JSON_ARRAY_ELEMENTS_TEXT": true,
	"JSONB_ARRAY_ELEMENTS_TEXT": true, "JSON_EACH": true, "JSONB_EACH": true, "JSON_EACH_TEXT": true,
	"JSONB_EACH_TEXT": true, "JSON_TYPEOF": true, "JSONB_TYPEOF": true, "JSON_ARRAY_LENGTH": true,
	"JSONB_ARRAY_LENGTH": true, "JSON_EXTRACT_PATH": true, "JSONB_EXTRACT_PATH": true,
	"JSON_EXTRACT_PATH_TEXT": true, "JSONB_EXTRACT_PATH_TEXT": true, "JSONB_SET": true, "JSONB_INSERT": true,
	"JSONB_PRETTY": true, "ROW_TO_JSON": true, "TO_JSON": true, "TO_JSONB": true, "ARRAY_TO_JSON": true,
	"JSON_OBJECT": true, "JSON_ARRAY": true, "JSON_EXTRACT": true, "JSON_UNQUOTE": true, "JSON_CONTAINS": true,
	"JSON_LENGTH": true, "JSON_KEYS": true, "JSON_TYPE": true,
	// Window functions.
	"ROW_NUMBER": true, "RANK": true, "DENSE_RANK": true, "PERCENT_RANK": true, "CUME_DIST": true, "NTILE": true,
	"LAG": true, "LEAD": true, "FIRST_VALUE": true, "LAST_VALUE": true, "NTH_VALUE": true,
	// Constructors and keywords that cannot be unquoted function names.
	"ARRAY": true, "ROW": true, "UNNEST": true, "GROUPING": true, "WITHIN": true, "POSITION": true,
	"IN": true, "EXISTS": true, "AS": true, "OVER": true, "FILTER": true, "SELECT": true,
	"AND": true, "OR": true, "NOT": true, "ON": true, "WHERE": true, "FROM": true, "JOIN": true, "LATERAL": true,
	"USING": true, "VALUES": true, "WHEN": true, "THEN": true, "ELSE": true, "CASE": true,
	"HAVING": true, "UNION": true, "INTERSECT": true, "EXCEPT": true, "ALL": true, "ANY": true, "SOME": true,
	"DISTINCT": true,
}

// MongoSystemDatabase reports whether name is one of MongoDB's own databases. They hold the
// users' credentials and the replication log, and Berth reads MongoDB as its root user.
func MongoSystemDatabase(name string) bool {
	return strings.EqualFold(name, "admin") || strings.EqualFold(name, "config") || strings.EqualFold(name, "local")
}

// ValidateDatabaseQuery intentionally supports a conservative SQL subset. Protocol-level
// preparation and read-only transactions independently enforce statement isolation.
func ValidateDatabaseQuery(text string, write bool) error {
	if len(text) == 0 || len(text) > DatabaseQueryMaxSQL {
		return errors.New("SQL must contain 1 to 32768 bytes")
	}
	var words []string
	for i := 0; i < len(text); {
		c := text[i]
		if c == '\'' || c == '"' || c == '`' {
			quote := c
			i++
			closed := false
			for i < len(text) {
				if text[i] == '\\' || text[i] == 0 {
					return errors.New("backslash escapes are not supported")
				}
				if text[i] == quote {
					i++
					if i < len(text) && text[i] == quote {
						i++
						continue
					}
					closed = true
					break
				}
				i++
			}
			if !closed {
				return errors.New("unterminated SQL string or identifier")
			}
			if strings.HasPrefix(strings.TrimSpace(text[i:]), "(") {
				return errors.New("quoted function calls are not supported")
			}
			continue
		}
		if c == ';' {
			if strings.TrimSpace(text[i+1:]) != "" {
				return errors.New("execute one statement at a time")
			}
			break
		}
		if c == '\\' || c == '$' || c == 0 || c == '#' || (i+1 < len(text) && ((c == '-' && text[i+1] == '-') || (c == '/' && text[i+1] == '*'))) {
			return errors.New("comments, dollar quoting and client commands are not supported")
		}
		if unicode.IsLetter(rune(c)) || c == '_' {
			j := i + 1
			for j < len(text) && (unicode.IsLetter(rune(text[j])) || unicode.IsDigit(rune(text[j])) || text[j] == '_') {
				j++
			}
			word := strings.ToUpper(text[i:j])
			if !write && strings.HasPrefix(strings.TrimSpace(text[j:]), "(") {
				if !readCallAllowed[word] || (i > 0 && strings.HasSuffix(strings.TrimSpace(text[:i]), ".")) {
					return errors.New("function is outside the read-only SQL subset")
				}
			}
			words = append(words, word)
			i = j
		} else {
			i++
		}
	}
	if len(words) == 0 {
		return errors.New("SQL statement is required")
	}
	switch words[0] {
	case "SELECT", "WITH":
	case "INSERT", "UPDATE", "DELETE":
		if !write {
			return errors.New("use confirmed write mode for mutations")
		}
	default:
		return errors.New("only SELECT, WITH, INSERT, UPDATE and DELETE are supported")
	}
	// These features escape a single data statement (files, sessions, transactions,
	// external connections or executable code). They are deliberately out of scope.
	for _, w := range words {
		if (!write || words[0] == "WITH") && (w == "INSERT" || w == "UPDATE" || w == "DELETE") {
			return errors.New("mutations in read mode or WITH are not supported")
		}
		switch w {
		case "INTO", "OUTFILE", "DUMPFILE", "LOAD_FILE", "SLEEP", "BENCHMARK", "SET_CONFIG", "DBLINK", "COPY", "CALL", "DO", "PRAGMA", "ATTACH", "DETACH", "BEGIN", "COMMIT", "ROLLBACK", "SET", "RESET", "CREATE", "ALTER", "DROP", "GRANT", "REVOKE", "VACUUM", "LOAD_EXTENSION":
			// INSERT INTO and UPDATE SET are the only allowed occurrences.
			if (w == "INTO" && write && words[0] == "INSERT") || (w == "SET" && write && words[0] == "UPDATE") {
				continue
			}
			return errors.New("administrative SQL is not supported")
		}
		if strings.HasPrefix(w, "PG_") || strings.HasPrefix(w, "LO_") {
			return errors.New("server administration functions are not supported")
		}
	}
	return nil
}
