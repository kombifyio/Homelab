package migrationclass

import "strings"

func startsConstraint(c *cursor) bool {
	for _, word := range []string{"constraint", "primary", "unique", "check", "foreign", "exclude"} {
		if c.peekWord(word) {
			return true
		}
	}
	return false
}

func (f *fileState) createTable(s *statement, c *cursor) *refusal {
	if c.words("if", "not", "exists") {
		return refuse("create_table_shape", s, "CREATE TABLE IF NOT EXISTS could skip an existing table and unlock changes to it")
	}
	name, ok := c.object()
	if !ok {
		return refuse("unparseable", s, "unreadable table name")
	}
	if refused := f.newTableName(s, name); refused != nil {
		return refused
	}
	elements, ok := c.group()
	if !ok {
		return refuse("create_table_shape", s, "only a column list creates a new table (no AS, PARTITION OF or OF type)")
	}
	if call, found := f.callOutsideAllowlist(elements); found {
		return refuse("ddl_function", s, "PostgreSQL can evaluate %s while it creates the table; a new table calls only built-in pure functions", call)
	}
	if !c.done() {
		if !c.words("with") {
			return refuse("create_table_shape", s, "a new table takes no INHERITS, PARTITION BY, USING, TABLESPACE or ON COMMIT clause")
		}
		if _, ok := c.group(); !ok || !c.done() {
			return refuse("create_table_shape", s, "unreadable table storage parameters")
		}
	}
	table := &newTable{statement: s, name: name}
	f.tables[name.relation()] = table
	f.order = append(f.order, name.relation())
	if refused := f.referencesExisting(s, elements); refused != nil {
		return refused
	}
	return f.tableElements(s, table, elements)
}

// tableElements records the columns of a new table and refuses LIKE.
func (f *fileState) tableElements(s *statement, table *newTable, elements []token) *refusal {
	for _, element := range splitTop(elements) {
		e := newCursor(element)
		switch {
		case e.done():
			return refuse("unparseable", s, "empty table element")
		case e.peekWord("like"):
			return refuse("create_table_shape", s, "CREATE TABLE ... LIKE copies an existing table")
		case startsConstraint(e):
			continue
		}
		if !f.addTableColumn(table, e.next()) {
			return refuse("unparseable", s, "unreadable column definition")
		}
	}
	return nil
}

// newTableName admits the name of a new table: no catalog or pg_ schema name,
// no built-in type name, no name PostgreSQL would truncate, and none the
// history or this migration already uses.
func (f *fileState) newTableName(s *statement, name objectName) *refusal {
	switch bare := bareName(name.last()); {
	case name.catalogName():
		return refuse("create_table_shape", s, "a pg_ name can resolve to a catalog relation")
	case tooLong(name):
		return refuse("identifier_too_long", s, "PostgreSQL truncates names longer than %d bytes, so the name can match another object", MaxIdentifierBytes)
	case typeWords[bare]:
		return refuse("create_table_shape", s, "a new table's row type %s would share its name with a built-in type", bare)
	case f.knownFunctions == nil:
		return refuse("table_history_unknown", s, "a new table needs the migration history to prove that no table, view or type of another schema has its name")
	case f.knownFunctions[HistoryRelationPrefix+bare]:
		return refuse("table_exists", s, "an earlier migration already names %s; a new table of that name in another schema can shadow it for running code", bare)
	case f.respelled(name):
		return refuse("ambiguous_relation", s, "%s can name a table this migration already creates", name.relation())
	}
	return nil
}

func (f *fileState) addTableColumn(table *newTable, column token) bool {
	name, ok := canonicalPart(column)
	if ok && f.tenantColumns[strings.ToLower(column.text)] {
		table.tenant = append(table.tenant, strings.ToLower(column.text))
	}
	return ok && name != ""
}

func (f *fileState) createIndex(s *statement, c *cursor) *refusal {
	concurrently := c.words("concurrently")
	c.words("if", "not", "exists")
	var name objectName
	if !c.peekWord("on") {
		var ok bool
		if name, ok = c.object(); !ok {
			return refuse("unparseable", s, "unreadable index name")
		}
	}
	if !c.words("on") {
		return refuse("unparseable", s, "unreadable CREATE INDEX")
	}
	c.words("only")
	table, ok := c.object()
	if !ok {
		return refuse("unparseable", s, "unreadable index table")
	}
	if f.tables[table.relation()] == nil {
		if concurrently {
			return refuse("concurrent_index_in_transaction", s, "CREATE INDEX CONCURRENTLY on an existing table must be alone in its file, outside a transaction")
		}
		return refuse("index_on_existing_table", s, "an index on an existing table must be built CONCURRENTLY, alone in its file")
	}
	if call, found := f.callOutsideAllowlist(c.rest()); found {
		return refuse("ddl_function", s, "PostgreSQL evaluates %s while it plans the index; an index calls only built-in pure functions", call)
	}
	if len(name.parts) > 0 {
		if name.catalogName() {
			return refuse("create_table_shape", s, "a pg_ name can resolve to a catalog relation")
		}
		if tooLong(name) {
			return refuse("identifier_too_long", s, "PostgreSQL truncates names longer than %d bytes, so the name can match another object", MaxIdentifierBytes)
		}
		f.indexes[name.relation()] = true
	}
	return nil
}

func (f *fileState) alterTable(s *statement, c *cursor) *refusal {
	c.words("if", "exists")
	c.words("only")
	name, ok := c.object()
	if !ok || c.done() {
		return refuse("unparseable", s, "unreadable ALTER TABLE")
	}
	actions := splitTop(c.rest())
	if table := f.tables[name.relation()]; table != nil {
		return f.alterNewTable(s, table, actions)
	}
	if f.respelled(name) {
		return refuse("ambiguous_relation", s, "%s can name a table this migration creates; write it the same way", name.relation())
	}
	if refused := f.lockExisting(s, name.relation()); refused != nil {
		return refused
	}
	for _, action := range actions {
		if refused := f.addColumn(s, name.relation(), action); refused != nil {
			return refused
		}
	}
	return nil
}

// alterNewTable admits the actions that complete a table this migration
// creates: row security, columns, constraints and column changes.
func (f *fileState) alterNewTable(s *statement, table *newTable, actions [][]token) *refusal {
	for _, action := range actions {
		if call, found := f.callOutsideAllowlist(action); found {
			return refuse("ddl_function", s, "PostgreSQL can evaluate %s while it changes the table; a new table calls only built-in pure functions", call)
		}
		if refused := f.referencesExisting(s, action); refused != nil {
			return refused
		}
		a := newCursor(action)
		switch {
		case a.words("enable", "row", "level", "security"):
			table.rlsEnabled = true
		case a.words("force", "row", "level", "security"):
			table.rlsForced = true
		case a.words("alter"):
		case a.words("add"):
			if startsConstraint(a) {
				continue
			}
			a.words("column")
			a.words("if", "not", "exists")
			if !f.addTableColumn(table, a.next()) {
				return refuse("unparseable", s, "unreadable ADD COLUMN")
			}
		default:
			return refuse("new_table_change", s, "a new table is completed only with row security, columns, constraints and column changes")
		}
	}
	return nil
}

var (
	columnStopWords = []string{"default", "not", "null", "constraint", "check", "unique", "primary", "references", "generated", "collate"}
	serialTypes     = setOf("serial", "bigserial", "smallserial", "serial2", "serial4", "serial8")
	builtinTypes    = setOf("text", "varchar", "char", "character", "bpchar", "bit", "boolean", "bool", "smallint",
		"integer", "int", "int2", "int4", "int8", "bigint", "numeric", "decimal", "real", "float", "float4",
		"float8", "date", "interval", "uuid", "jsonb", "json", "bytea", "inet", "cidr", "macaddr", "tsvector",
		"timestamptz", "timetz")
)

// addColumn admits one ADD COLUMN action on an existing table. A column added
// with IF NOT EXISTS may already exist, so it unlocks no backfill or comment.
func (f *fileState) addColumn(s *statement, table string, action []token) *refusal {
	a := newCursor(action)
	if !a.words("add") {
		return refuse("existing_table_change", s, "on an existing table only ADD COLUMN is expand")
	}
	if startsConstraint(a) {
		return refuse("existing_table_change", s, "a constraint on an existing table can fail on existing rows and narrows writes")
	}
	a.words("column")
	ifNotExists := a.words("if", "not", "exists")
	columnToken := a.next()
	column, ok := canonicalPart(columnToken)
	if !ok || a.done() {
		return refuse("unparseable", s, "unreadable ADD COLUMN")
	}
	if f.tenantColumns[strings.ToLower(columnToken.text)] {
		return refuse("tenant_column_on_existing_table", s, "tenant column %s makes an existing table a tenant table, whose row security this migration cannot prove", columnToken.text)
	}
	if refused := columnDefinition(s, column, a.rest()); refused != nil {
		return refused
	}
	if !ifNotExists {
		if f.added[table] == nil {
			f.added[table] = map[string]bool{}
		}
		f.added[table][column] = true
	}
	return nil
}

func columnDefinition(s *statement, column string, definition []token) *refusal {
	typeEnd := topWord(definition, columnStopWords...)
	if typeEnd == 0 {
		return refuse("unparseable", s, "ADD COLUMN %s has no type", column)
	}
	if typeEnd < 0 {
		typeEnd = len(definition)
	}
	if serialTypes[definition[0].text] {
		return refuse("column_definition", s, "a serial column on an existing table fills every row from a sequence")
	}
	if !builtinType(definition[:typeEnd]) {
		return refuse("column_type", s, "a new column on an existing table needs a built-in type; a domain or extension type can carry defaults and checks")
	}
	hasDefault, notNull := false, false
	for c := newCursor(definition[typeEnd:]); !c.done(); {
		switch {
		case c.words("not", "null"):
			notNull = true
		case c.words("null"):
		case c.words("default"):
			value := c.rest()
			end := len(value)
			if stop := topWord(value[min(1, len(value)):], columnStopWords...); stop >= 0 {
				end = stop + 1
			}
			isNull, ok := defaultValue(value[:end])
			if !ok {
				return refuse("column_default", s, "the default of %s on an existing table must be a constant", column)
			}
			hasDefault = !isNull
			c.at += end
		default:
			return refuse("column_definition", s, "a new column on an existing table carries no constraint, generated value, identity, reference or collation")
		}
	}
	if notNull && !hasDefault {
		return refuse("not_null_without_default", s, "a NOT NULL column on an existing table needs a non-null constant default, or older inserts fail")
	}
	return nil
}

// defaultValue admits a literal (string, number, TRUE, FALSE, NULL) with
// optional casts to built-in types, which PostgreSQL stores without rewriting
// rows; isNull reports a NULL default.
func defaultValue(tokens []token) (isNull, ok bool) {
	segments := [][]token{{}}
	for _, t := range tokens {
		if t.isPunct("::") {
			segments = append(segments, []token{})
			continue
		}
		segments[len(segments)-1] = append(segments[len(segments)-1], t)
	}
	for _, segment := range segments[1:] {
		if !builtinType(segment) {
			return false, false
		}
	}
	literal := segments[0]
	switch {
	case len(literal) == 1 && literal[0].is("null"):
		return true, true
	case len(literal) == 1:
		t := literal[0]
		return false, t.kind == tokString || t.kind == tokNumber || t.is("true") || t.is("false")
	case len(literal) == 2:
		return false, (literal[0].isPunct("-") || literal[0].isPunct("+")) && literal[1].kind == tokNumber
	}
	return false, false
}

// builtinType admits a built-in scalar type with optional modifiers and array
// bounds.
func builtinType(tokens []token) bool {
	c := newCursor(tokens)
	return builtinTypePrefix(c) && c.done()
}

// builtinTypePrefix consumes one built-in type at the cursor.
func builtinTypePrefix(c *cursor) bool {
	if c.words("pg_catalog") && !c.punct(".") {
		return false
	}
	switch {
	case c.words("double", "precision"):
	case c.words("character", "varying"), c.words("char", "varying"), c.words("bit", "varying"):
		if !typeModifier(c) {
			return false
		}
	case c.words("timestamp"), c.words("time"):
		if !typeModifier(c) {
			return false
		}
		if !c.words("with", "time", "zone") {
			c.words("without", "time", "zone")
		}
	default:
		if t := c.next(); t.kind != tokWord || !builtinTypes[t.text] || !typeModifier(c) {
			return false
		}
	}
	for c.punct("[") {
		if c.peek().kind == tokNumber {
			c.next()
		}
		if !c.punct("]") {
			return false
		}
	}
	return true
}

func typeModifier(c *cursor) bool {
	if !c.peekPunct("(") {
		return true
	}
	inner, ok := c.group()
	if !ok || len(inner)%2 == 0 {
		return false
	}
	for i, t := range inner {
		if i%2 == 0 && t.kind != tokNumber || i%2 == 1 && !t.isPunct(",") {
			return false
		}
	}
	return true
}
