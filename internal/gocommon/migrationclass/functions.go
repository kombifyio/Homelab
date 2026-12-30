package migrationclass

import (
	"slices"
	"strings"
)

func (f *fileState) createFunction(s *statement, c *cursor) *refusal {
	name, ok := c.object()
	if !ok || !c.peekPunct("(") {
		return refuse("unparseable", s, "unreadable function signature")
	}
	arguments, ok := c.group()
	if !ok {
		return refuse("unparseable", s, "unreadable function signature")
	}
	bare := bareName(name.last())
	switch {
	case tooLong(name):
		return refuse("identifier_too_long", s, "PostgreSQL truncates names longer than %d bytes, so the name can match another function", MaxIdentifierBytes)
	case f.knownFunctions == nil:
		return refuse("function_history_unknown", s, "a new function needs the migration history to prove its name is new")
	case f.knownFunctions[bare]:
		return refuse("function_exists", s, "an earlier migration already uses the routine name %s; an overload can change which function existing calls resolve to", bare)
	case pureFunctions[bare], typeWords[bare], callKeywords[bare]:
		return refuse("function_shadows_builtin", s, "a function named %s can shadow a built-in function or keyword", bare)
	case hasWordPair(c.rest(), "security", "definer"):
		return refuse("function_security_definer", s, "a SECURITY DEFINER function is executable by PUBLIC with the owner's rights")
	case !routineLanguage(c.rest()):
		return refuse("function_language", s, "a new function is LANGUAGE sql or plpgsql; a C or internal function binds native code")
	case !ValidFunctionPrefix(f.functionPrefix):
		return refuse("function_prefix", s, "the product declares no valid function prefix, so no new function is expand")
	case !strings.HasPrefix(bare, f.functionPrefix):
		return refuse("function_prefix", s, "a new function is named %s..., so it cannot share a name with a built-in or extension function, which PostgreSQL could resolve to it", f.functionPrefix)
	}
	if refused := routineCasts(s, arguments, c.rest()); refused != nil {
		return refused
	}
	f.functions[bare] = true
	f.qualifiedFunctions[name.relation()] = append(f.qualifiedFunctions[name.relation()], argumentTypes(arguments))
	return nil
}

const languageSQL = "sql"

// routineCasts refuses a cast or typed literal of a type that is not built in
// in a new function's argument defaults, its clauses and, for LANGUAGE sql,
// its body: PostgreSQL reads all of them while it creates the function.
func routineCasts(s *statement, arguments, clauses []token) *refusal {
	tokens := append([]token{}, arguments...)
	sql := false
	for i := 0; i < len(clauses); i++ {
		if clauses[i].is("language") && i+1 < len(clauses) {
			name := strings.ToLower(strings.Trim(clauses[i+1].text, "'"))
			sql = sql || name == languageSQL
			i++
			continue
		}
		tokens = append(tokens, clauses[i])
	}
	if cast, found := castOutsideAllowlist(tokens); found {
		return refuse("ddl_function", s, "PostgreSQL evaluates %s while it creates the function; a new function casts only to built-in types", cast)
	}
	if !sql {
		return nil
	}
	for i := 0; i+1 < len(tokens); i++ {
		if !tokens[i].is("as") {
			continue
		}
		body, ok := routineBody(tokens[i+1])
		if !ok {
			continue
		}
		statements, err := lexStatements(body, s.line)
		if err != nil {
			return refuse("unparseable", s, "unreadable SQL function body: %v", err)
		}
		for _, inner := range statements {
			if cast, found := castOutsideAllowlist(inner.tokens); found {
				return refuse("ddl_function", s, "PostgreSQL analyzes the SQL function body and evaluates %s while it creates the function", cast)
			}
		}
	}
	return nil
}

// routineBody returns the text of a quoted function body.
func routineBody(t token) (string, bool) {
	switch t.kind {
	case tokDollar:
		end := strings.Index(t.text[1:], "$")
		if end < 0 || len(t.text) < 2*(end+2) {
			return "", false
		}
		tag := t.text[:end+2]
		return t.text[len(tag) : len(t.text)-len(tag)], true
	case tokString:
		if !strings.HasPrefix(t.text, "'") {
			return "", false
		}
		return strings.ReplaceAll(strings.TrimSuffix(strings.TrimPrefix(t.text, "'"), "'"), "''", "'"), true
	}
	return "", false
}

// routineLanguage requires a top-level LANGUAGE clause naming sql or plpgsql;
// a RETURNS TABLE column may be named language.
func routineLanguage(tokens []token) bool {
	found, depth := false, 0
	for i := 0; i+1 < len(tokens); i++ {
		switch {
		case opens(tokens[i]):
			depth++
		case closes(tokens[i]):
			depth--
		}
		if depth > 0 || !tokens[i].is("language") {
			continue
		}
		found = true
		language := tokens[i+1]
		name := language.text
		switch language.kind {
		case tokWord, tokQuoted:
		case tokString:
			name = strings.ToLower(strings.Trim(name, "'"))
		default:
			return false
		}
		if name != languageSQL && name != "plpgsql" {
			return false
		}
	}
	return found
}

// argumentTypes renders a routine's input argument types, so a grant can be
// matched to the overload it names: modes, argument names and defaults are
// dropped and OUT arguments skipped, as PostgreSQL identifies a routine.
func argumentTypes(arguments []token) string {
	var types []string
	for _, element := range splitTop(arguments) {
		if len(element) == 0 || element[0].is("out") {
			continue
		}
		parts := []string{}
		for _, t := range argumentType(element) {
			parts = append(parts, t.text)
		}
		types = append(types, strings.Join(parts, " "))
	}
	return strings.Join(types, ", ")
}

// argumentType reduces one input argument to its type tokens.
func argumentType(element []token) []token {
	if element[0].is("in") || element[0].is("inout") || element[0].is("variadic") {
		element = element[1:]
	}
	if at := topWord(element, "default"); at >= 0 {
		element = element[:at]
	}
	if at := slices.IndexFunc(element, func(t token) bool { return t.isPunct("=") }); at >= 0 {
		element = element[:at]
	}
	if len(element) > 1 && !builtinType(element) && !element[1].isPunct(".") && !opens(element[1]) {
		element = element[1:]
	}
	return element
}

// pureFunctions are the built-in functions a backfill or a concurrently built
// index may evaluate on existing rows. Any other call could run arbitrary code
// while the migration holds its locks.
var pureFunctions = setOf(
	"coalesce", "nullif", "greatest", "least", "lower", "upper", "btrim", "ltrim", "rtrim", "trim",
	"substr", "substring", "left", "right", "length", "char_length", "octet_length", "replace",
	"split_part", "concat", "concat_ws", "format", "md5", "encode", "decode", "to_char", "to_date",
	"to_number", "to_timestamp", "to_json", "to_jsonb", "jsonb_build_object", "jsonb_build_array",
	"json_build_object", "json_build_array", "jsonb_set", "jsonb_strip_nulls", "jsonb_typeof",
	"jsonb_array_length", "array_length", "array_position", "cardinality", "string_to_array",
	"array_to_string", "regexp_replace", "starts_with", "lpad", "rpad", "position", "strpos", "abs",
	"round", "floor", "ceil", "ceiling", "trunc", "mod", "date_trunc", "date_part", "extract",
	"make_interval", "now", "statement_timestamp", "transaction_timestamp", "gen_random_uuid",
	"count", "min", "max", "sum", "avg", "bool_and", "bool_or", "string_agg", "array_agg",
	"jsonb_agg", "jsonb_object_agg", "row_number", "to_tsvector", "setweight", "current_setting",
)

// typeWords name built-in types; before "(" they carry a type modifier or a
// built-in cast.
var typeWords = func() map[string]bool {
	words := setOf("varying", "timestamp", "time")
	for word := range builtinTypes {
		words[word] = true
	}
	return words
}()

// callKeywords are PostgreSQL reserved and column-name keywords that precede
// a parenthesis and can never name a function. Unreserved keywords such as
// filter or over can, so they count as calls except right after ")".
var callKeywords = setOf(
	"in", "exists", "any", "all", "some", "values", "array", "row", "as", "using", "on", "when",
	"then", "else", "where", "from", "lateral", "select", "and", "or", "not", "between", "case",
	"distinct", "having", "limit", "offset", "returning", "into", "with", "union", "intersect", "except",
	"only", "group", "order", "table", "default", "check", "unique", "primary", "references", "for", "to",
)

// clauseAfterParen are unreserved keywords that open a clause right after a
// closing parenthesis: agg(...) FILTER (...), f(...) OVER (...), INCLUDE (...).
var clauseAfterParen = setOf("filter", "over", "include")

// isCallAt reports whether tokens[i] names a function that tokens[i+1] calls.
func isCallAt(tokens []token, i int) bool {
	t := tokens[i]
	if t.kind != tokWord && t.kind != tokQuoted || i+1 >= len(tokens) || !tokens[i+1].isPunct("(") {
		return false
	}
	previous := token{kind: tokPunct}
	if i > 0 {
		previous = tokens[i-1]
	}
	switch {
	case referencedTable(tokens, i):
		return false
	case previous.isPunct(".") || t.kind == tokQuoted:
		return true
	}
	return !syntaxParenthesis(tokens, i)
}

// syntaxParenthesis reports an unqualified word whose parenthesis is SQL
// syntax rather than a call.
func syntaxParenthesis(tokens []token, i int) bool {
	t, previous := tokens[i], token{kind: tokPunct}
	if i > 0 {
		previous = tokens[i-1]
	}
	switch {
	case callKeywords[t.text]:
		return true
	case clauseAfterParen[t.text]:
		return previous.isPunct(")")
	case t.is("key"):
		return previous.is("primary") || previous.is("foreign")
	}
	// USING <index method> opens the column list of an index or an exclusion
	// constraint, never an ALTER COLUMN ... USING expression.
	return previous.is("using") && indexMethods[t.text] && (i == 1 || tokens[i-2].is("exclude"))
}

// referencedTable reports a table name after REFERENCES, whose parenthesis
// lists columns.
func referencedTable(tokens []token, i int) bool {
	j := i - 1
	if j >= 1 && tokens[j].isPunct(".") {
		j -= 2
	}
	return j >= 0 && tokens[j].is("references")
}

// callOutsideAllowlist finds a call that is not provably a built-in pure
// function: any other name, a pure name qualified by a schema other than
// pg_catalog, a pure name some migration of the product also defines, CAST
// (...), or a cast or typed literal of a type that is not built in.
func (f *fileState) callOutsideAllowlist(tokens []token) (string, bool) {
	if cast, found := castOutsideAllowlist(tokens); found {
		return cast, true
	}
	for i := range tokens {
		if !isCallAt(tokens, i) || f.builtinCall(tokens, i) {
			continue
		}
		return tokens[i].text, true
	}
	return "", false
}

// castOutsideAllowlist finds a :: cast or a typed literal (t 'x') of a type
// that is not built in: PostgreSQL runs that type's input or cast function
// while it reads the statement, and a domain's checks with it.
func castOutsideAllowlist(tokens []token) (string, bool) {
	for i := range tokens {
		if tokens[i].isPunct("::") {
			c := &cursor{tokens: tokens, at: i + 1}
			if !builtinTypePrefix(c) || c.peekPunct(".") {
				return "a :: cast to a type that is not built in", true
			}
			continue
		}
		if i+1 < len(tokens) && (tokens[i+1].kind == tokString || tokens[i+1].kind == tokDollar) && typedLiteral(tokens, i) {
			return "a literal typed " + tokens[i].text, true
		}
		if tokens[i].is("cast") && i+1 < len(tokens) && tokens[i+1].isPunct("(") {
			inner, ok := (&cursor{tokens: tokens, at: i + 1}).group()
			if as := topWord(inner, "as"); !ok || as < 0 || !builtinType(inner[as+1:]) {
				return "a CAST to a type that is not built in", true
			}
		}
	}
	return "", false
}

// stringKeywords are reserved words that precede a string literal as SQL
// syntax; being reserved, they never name its type. RETURN opens an SQL
// function body, and b, x and n are the bit, hex and national string prefixes.
var stringKeywords = setOf("default", "then", "else", "when", "case", "and", "or", "not", "to", "from", "for", "as",
	"between", "symmetric", "asymmetric", "in", "select", "both", "leading", "trailing", "placing", "any", "all",
	"some", "using", "with", "on", "where", "having", "values", "return", "b", "x", "n")

// operatorKeywords can also name a type, so before a string they are
// operators only right after an operand.
var operatorKeywords = setOf("is", "like", "ilike", "similar", "escape")

// typedLiteral reports tokens[i] typing the string literal after it: a
// quoted or qualified type name, or a word that is neither a built-in type nor
// syntax before a string.
func typedLiteral(tokens []token, i int) bool {
	t, previous := tokens[i], token{kind: tokPunct}
	if i > 0 {
		previous = tokens[i-1]
	}
	switch {
	case t.kind == tokQuoted:
		return true
	case t.kind != tokWord:
		return false
	case previous.isPunct("."):
		return true
	case typeWords[t.text], stringKeywords[t.text]:
		return false
	case operatorKeywords[t.text]:
		return !endsOperand(previous)
	case t.is("zone"):
		return !previous.is("time")
	case t.is("precision"):
		return !previous.is("double")
	}
	return true
}

func endsOperand(t token) bool {
	switch t.kind {
	case tokWord, tokQuoted, tokString, tokDollar, tokNumber, tokParam:
		return true
	}
	return closes(t)
}

// builtinCall admits a pure function or a type modifier that no migration of
// the product shadows, unqualified (pg_catalog comes first in the default
// search path) or qualified by pg_catalog.
func (f *fileState) builtinCall(tokens []token, i int) bool {
	name := tokens[i].text
	if tokens[i].kind != tokWord || !pureFunctions[name] && !typeWords[name] || f.knownFunctions == nil || f.knownFunctions[name] || f.functions[name] {
		return false
	}
	return i < 2 || !tokens[i-1].isPunct(".") || tokens[i-2].is("pg_catalog")
}
