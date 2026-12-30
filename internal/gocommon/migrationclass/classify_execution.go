package migrationclass

import (
	"regexp"
	"strings"
)

var (
	contractMarker = regexp.MustCompile(`(?im)^[ \t]*--[ \t]*kombify:migration[ \t]+contract\b`)
	// noTransactionMarker is the AI Platform runner's line-1 marker for a file
	// it applies statement by statement outside a transaction. Found on any
	// line it only restricts: such a file may hold one concurrent index.
	noTransactionMarker = regexp.MustCompile(`(?im)^[ \t]*--[ \t]*kombify:migration[ \t]+no-transaction\b`)
)

func (r Rules) classify(migration Migration, knownFunctions map[string]bool) ([]string, *refusal) {
	statements, noTransaction, refused := r.readStatements(migration)
	if refused != nil {
		return nil, refused
	}
	explicit := false
	if isTransactionStart(statements[0]) {
		if len(statements) < 2 || !isTransactionEnd(statements[len(statements)-1]) {
			return nil, refuse("transaction_control", &statements[0], "BEGIN without a final COMMIT")
		}
		statements, explicit = statements[1:len(statements)-1], true
	}
	for i := range statements {
		if isTransactionControl(statements[i]) {
			return nil, refuse("transaction_control", &statements[i], "transaction control inside a migration")
		}
	}
	if len(statements) == 1 && !explicit && isConcurrentIndex(statements[0]) {
		if r.Format == FormatGoose && !noTransaction {
			return nil, refuse("concurrent_index_in_transaction", &statements[0], "CREATE INDEX CONCURRENTLY needs -- +goose NO TRANSACTION")
		}
		name, refused := concurrentIndex(&statements[0])
		if refused != nil {
			return nil, refused
		}
		return []string{name}, nil
	}
	if noTransaction {
		return nil, refuse("no_transaction", &statements[0], "a migration outside a transaction may hold only one CREATE INDEX CONCURRENTLY")
	}
	if len(statements) == 0 {
		return nil, refuse("empty", nil, "the migration has no statement inside its transaction")
	}
	return nil, r.transaction(statements, knownFunctions)
}

// readStatements applies the file-level rules and returns the statements the
// runner applies forward and whether they run outside a transaction.
func (r Rules) readStatements(migration Migration) ([]statement, bool, *refusal) {
	if !migration.SQL {
		return nil, false, refuse("not_sql", nil, "a non-SQL migration cannot be proved expand")
	}
	if r.ExpandSuffix != "" && !strings.HasSuffix(migration.Name, r.ExpandSuffix) {
		return nil, false, refuse("product_rule", nil, "the product admits only %s files as expand", r.ExpandSuffix)
	}
	body := string(migration.Body)
	if match := contractMarker.FindStringIndex(body); match != nil {
		return nil, false, refuse("marked_contract", nil, "the file is marked -- kombify:migration contract (line %d)", strings.Count(body[:match[0]], "\n")+1)
	}
	section, firstLine, noTransaction, refused := r.forwardSection(body)
	if refused != nil {
		return nil, false, refused
	}
	noTransaction = noTransaction || noTransactionMarker.MatchString(body)
	statements, err := lexStatements(section, firstLine)
	if err != nil {
		return nil, false, refuse("unparseable", nil, "%v", err)
	}
	if len(statements) == 0 {
		return nil, false, refuse("empty", nil, "the migration has no statement")
	}
	return statements, noTransaction, nil
}

// transaction classifies the statements of one transactional migration.
func (r Rules) transaction(statements []statement, knownFunctions map[string]bool) *refusal {
	state := newFileState(r, knownFunctions)
	firstWork, lockAt, statementAt := -1, -1, -1
	for i := range statements {
		s := &statements[i]
		if !s.tokens[0].is("set") {
			if firstWork < 0 {
				firstWork = i
			}
			if refused := state.statement(s); refused != nil {
				return refused
			}
			continue
		}
		setting, refused := setLocal(s)
		if refused != nil {
			return refused
		}
		lockAt, statementAt = firstTimeout(setting, "lock_timeout", lockAt, i), firstTimeout(setting, "statement_timeout", statementAt, i)
	}
	if firstWork < 0 {
		return refuse("empty", nil, "the migration only sets timeouts")
	}
	if lockAt < 0 || lockAt > firstWork || statementAt < 0 || statementAt > firstWork {
		return refuse("timeouts_missing", &statements[firstWork], "the transaction must SET LOCAL lock_timeout and statement_timeout before its first statement")
	}
	return state.tenantTablesIsolated()
}

func firstTimeout(setting, name string, seen, at int) int {
	if setting == name && seen < 0 {
		return at
	}
	return seen
}

// forwardSection returns the part of the file the runner applies forward, the
// line it starts on and whether it runs outside a transaction.
func (r Rules) forwardSection(body string) (string, int, bool, *refusal) {
	switch r.Format {
	case FormatGoose:
		return gooseUpSection(body)
	case FormatGolangMigrate, FormatPlain:
		return body, 1, false, nil
	}
	return "", 0, false, refuse("format", nil, "unknown migration format %q", r.Format)
}

var gooseAnnotations = []string{"Up", "Down", "StatementBegin", "StatementEnd", "NO TRANSACTION", "ENVSUB ON", "ENVSUB OFF"}

// gooseUpSection reads goose annotations the way pressly/goose v3.28 does: a
// comment line containing the exact "+goose" is an annotation, whose command
// compares without case. A comment that only looks like an annotation in
// another spelling is refused, because goose would run it as SQL.
func gooseUpSection(body string) (string, int, bool, *refusal) {
	lines := strings.SplitAfter(body, "\n")
	start, end, noTransaction := -1, len(lines), false
	for i, line := range lines {
		text := strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		trimmed := strings.TrimSpace(text)
		if !strings.HasPrefix(trimmed, "--") || !strings.Contains(strings.ToLower(text), "+goose") {
			continue
		}
		command, ok := gooseAnnotation(text)
		if !ok {
			return "", 0, false, refuse("goose_annotation", nil, "line %d is not a goose annotation goose reads the same way: %q", i+1, trimmed)
		}
		switch command {
		case "Up":
			if start >= 0 {
				return "", 0, false, refuse("goose_annotation", nil, "line %d repeats -- +goose Up", i+1)
			}
			start = i + 1
		case "Down":
			if start < 0 {
				return "", 0, false, refuse("goose_up_missing", nil, "-- +goose Down comes before -- +goose Up")
			}
			if end == len(lines) {
				end = i
			}
		case "NO TRANSACTION":
			noTransaction = true
		case "ENVSUB ON":
			return "", 0, false, refuse("goose_envsub", nil, "environment substitution makes the applied SQL unknowable")
		}
	}
	if start < 0 {
		return "", 0, false, refuse("goose_up_missing", nil, "the file has no -- +goose Up section")
	}
	return strings.Join(lines[start:end], ""), start + 1, noTransaction, nil
}

func gooseAnnotation(line string) (string, bool) {
	if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") || !strings.Contains(line, "+goose") {
		return "", false
	}
	command := strings.Replace(strings.ReplaceAll(line, "--", ""), "+goose", "", 1)
	if strings.Contains(command, "+goose") {
		return "", false
	}
	command = strings.TrimSpace(command)
	for _, annotation := range gooseAnnotations {
		if strings.EqualFold(annotation, command) {
			return annotation, true
		}
	}
	return "", false
}

func isTransactionStart(s statement) bool {
	t := s.tokens
	return t[0].is("begin") || len(t) > 1 && t[0].is("start") && t[1].is("transaction")
}

func isTransactionEnd(s statement) bool {
	t := s.tokens
	return (t[0].is("commit") || t[0].is("end")) && (len(t) == 1 || len(t) == 2 && (t[1].is("transaction") || t[1].is("work")))
}

func isTransactionControl(s statement) bool {
	switch first := s.tokens[0]; {
	case first.is("begin"), first.is("commit"), first.is("end"), first.is("rollback"), first.is("abort"),
		first.is("savepoint"), first.is("release"), first.is("prepare"):
		return true
	case first.is("start") && len(s.tokens) > 1 && s.tokens[1].is("transaction"):
		return true
	}
	return false
}
