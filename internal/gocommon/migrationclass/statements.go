package migrationclass

import (
	"slices"
	"strings"
)

type newTable struct {
	statement  *statement
	name       objectName
	tenant     []string
	rlsEnabled bool
	rlsForced  bool
	policies   []policy
}

// fileState tracks the objects one migration creates and the columns it adds,
// in statement order: an object is usable only after the statement creating it.
type fileState struct {
	tenantColumns  map[string]bool
	runtimeRoles   map[string]bool
	knownFunctions map[string]bool
	tables         map[string]*newTable
	order          []string
	added          map[string]map[string]bool
	indexes        map[string]bool
	functions      map[string]bool
	// qualifiedFunctions holds the argument types of created functions by
	// their written name; only a schema-qualified one can be granted, since an
	// unqualified grant can resolve to a pg_catalog function first.
	qualifiedFunctions map[string][]string
	functionPrefix     string
	// existing holds the existing tables the migration locks, by written name.
	existing  map[string]bool
	backfills int
}

func newFileState(rules Rules, knownFunctions map[string]bool) *fileState {
	state := &fileState{
		tenantColumns:  map[string]bool{},
		runtimeRoles:   map[string]bool{},
		knownFunctions: knownFunctions,
		tables:         map[string]*newTable{},
		added:          map[string]map[string]bool{},
		indexes:        map[string]bool{},
		functions:      map[string]bool{},

		qualifiedFunctions: map[string][]string{},
		functionPrefix:     rules.FunctionPrefix,
		existing:           map[string]bool{},
	}
	for _, column := range append(append([]string{}, DefaultTenantColumns...), rules.TenantColumns...) {
		state.tenantColumns[strings.ToLower(column)] = true
	}
	for _, role := range rules.RuntimeRoles {
		state.runtimeRoles[role] = true
	}
	return state
}

func (f *fileState) statement(s *statement) *refusal {
	c := newCursor(s.tokens)
	switch {
	case c.words("create", "or", "replace"):
		return refuse("create_or_replace", s, "CREATE OR REPLACE changes an existing definition")
	case c.words("create", "table"), c.words("create", "unlogged", "table"):
		return f.createTable(s, c)
	case c.words("create", "index"), c.words("create", "unique", "index"):
		return f.createIndex(s, c)
	case c.words("create", "function"):
		return f.createFunction(s, c)
	case c.words("create", "policy"):
		return f.createPolicy(s, c)
	case c.words("create", "trigger"), c.words("create", "constraint", "trigger"):
		return f.createTrigger(s, c)
	case c.words("alter", "table"):
		return f.alterTable(s, c)
	case c.words("grant"):
		return f.grant(s, c)
	case c.words("update"):
		return f.update(s, c)
	case c.words("insert", "into"):
		return f.insert(s, c)
	case c.words("comment", "on"):
		return f.comment(s, c)
	}
	return refuse("not_on_allowlist", s, "the statement is not on the expand allowlist")
}

// lockExisting records an existing table the migration locks. Each lock is
// held until the migration commits, so a wait for a second one would stack on
// top of the first.
func (f *fileState) lockExisting(s *statement, table string) *refusal {
	f.existing[table] = true
	if len(f.existing) > MaxExistingTables {
		return refuse("lock_scope", s, "a migration changes, backfills or references at most %d existing table; each lock is held until it commits", MaxExistingTables)
	}
	return nil
}

// referencesExisting locks every existing table a foreign key in tokens
// references: the key takes a lock on it and adds triggers there.
func (f *fileState) referencesExisting(s *statement, tokens []token) *refusal {
	for i, t := range tokens {
		if !t.is("references") {
			continue
		}
		c := &cursor{tokens: tokens, at: i + 1}
		name, ok := c.object()
		if !ok {
			return refuse("unparseable", s, "unreadable REFERENCES")
		}
		if f.tables[name.relation()] != nil {
			continue
		}
		if refused := f.lockExisting(s, name.relation()); refused != nil {
			return refused
		}
	}
	return nil
}

// respelled reports a name that is not written like a table this migration
// creates but can name it ("public.notes" for "notes").
func (f *fileState) respelled(name objectName) bool {
	if f.tables[name.relation()] != nil {
		return false
	}
	last := bareName(name.last())
	for _, created := range f.order {
		if bareName(f.tables[created].name.last()) == last {
			return true
		}
	}
	return false
}

func (f *fileState) grant(s *statement, c *cursor) *refusal {
	rest := c.rest()
	on := topWord(rest, "on")
	if on < 0 {
		return refuse("grant_shape", s, "granting a role is not expand")
	}
	columnLevel := hasGroup(rest[:on])
	c.at += on + 1
	function := false
	switch {
	case c.words("table"):
	case c.words("function"), c.words("routine"), c.words("procedure"):
		function = true
	case startsGrantScope(c):
		return refuse("grant_shape", s, "only grants on tables and functions this migration creates are expand")
	}
	if columnLevel && function {
		return refuse("grant_shape", s, "unreadable column grant")
	}
	rest = c.rest()
	to := topWord(rest, "to")
	if to < 0 {
		return refuse("unparseable", s, "unreadable GRANT")
	}
	if refused := f.grantObjects(s, function, rest[:to]); refused != nil {
		return refused
	}
	return f.grantRoles(s, rest[to+1:])
}

func startsGrantScope(c *cursor) bool {
	for _, word := range []string{"all", "sequence", "schema", "database", "domain", "type", "language", "large", "foreign", "tablespace", "parameter"} {
		if c.peekWord(word) {
			return true
		}
	}
	return false
}

func (f *fileState) grantObjects(s *statement, function bool, objects []token) *refusal {
	for _, object := range splitTop(objects) {
		o := newCursor(object)
		name, ok := o.object()
		var arguments []token
		named := false
		if ok && function && !o.done() {
			arguments, ok = o.group()
			named = true
		}
		if !ok || !o.done() {
			return refuse("unparseable", s, "unreadable grant object")
		}
		created := f.tables[name.relation()] != nil
		if function {
			// An unqualified or pg_catalog name can resolve to a catalog
			// function, and other argument types to another overload.
			created = len(name.parts) > 1 && name.parts[0] != "pg_catalog" && len(f.qualifiedFunctions[name.relation()]) > 0
			if created && named {
				created = slices.Contains(f.qualifiedFunctions[name.relation()], argumentTypes(arguments))
			}
		}
		if !created {
			return refuse("object_not_created", s, "a grant on %s changes access to an object this migration does not create", name.relation())
		}
	}
	return nil
}

func (f *fileState) grantRoles(s *statement, roles []token) *refusal {
	if topWord(roles, "with", "granted") >= 0 {
		return refuse("grant_shape", s, "WITH GRANT OPTION and GRANTED BY are not expand")
	}
	if len(f.runtimeRoles) == 0 {
		return refuse("grant_role", s, "the product declares no runtime roles, so no grant is expand")
	}
	for _, role := range splitTop(roles) {
		if len(role) != 1 || !f.runtimeRole(role[0]) {
			return refuse("grant_role", s, "grants go only to declared runtime roles, never PUBLIC")
		}
	}
	return nil
}

// runtimeRole compares a grantee as PostgreSQL resolves it: an unquoted name
// lower-cased, a quoted name exactly.
func (f *fileState) runtimeRole(t token) bool {
	switch t.kind {
	case tokWord:
		return t.text != "public" && f.runtimeRoles[t.text]
	case tokQuoted:
		return f.runtimeRoles[t.text]
	}
	return false
}

func (f *fileState) comment(s *statement, c *cursor) *refusal {
	if !f.commentTarget(c) || !c.words("is") {
		return refuse("object_not_created", s, "comments are expand only on objects this migration creates or columns it adds")
	}
	if value := c.next(); value.kind != tokString && !value.is("null") || !c.done() {
		return refuse("unparseable", s, "unreadable COMMENT")
	}
	return nil
}

func (f *fileState) commentTarget(c *cursor) bool {
	switch {
	case c.words("table"):
		name, ok := c.object()
		return ok && f.tables[name.relation()] != nil
	case c.words("column"):
		return f.commentColumn(c)
	case c.words("index"):
		name, ok := c.object()
		return ok && f.indexes[name.relation()]
	case c.words("function"):
		return f.commentFunction(c)
	case c.words("policy"), c.words("trigger"), c.words("constraint"):
		if _, ok := c.object(); !ok || !c.words("on") {
			return false
		}
		name, ok := c.object()
		return ok && f.tables[name.relation()] != nil
	}
	return false
}

func (f *fileState) commentColumn(c *cursor) bool {
	name, ok := c.object()
	if !ok || len(name.parts) < 2 {
		return false
	}
	table := objectName{parts: name.parts[:len(name.parts)-1]}.relation()
	return f.tables[table] != nil || f.added[table][name.last()]
}

// commentFunction admits a comment on a function this migration creates,
// named like a grant: schema-qualified, with its own argument types if any.
func (f *fileState) commentFunction(c *cursor) bool {
	name, ok := c.object()
	if !ok || len(name.parts) < 2 || name.parts[0] == "pg_catalog" {
		return false
	}
	signatures := f.qualifiedFunctions[name.relation()]
	if !c.peekPunct("(") {
		return len(signatures) > 0
	}
	arguments, ok := c.group()
	return ok && slices.Contains(signatures, argumentTypes(arguments))
}
