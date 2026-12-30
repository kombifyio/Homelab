package migrationclass

import "strings"

type policy struct {
	statement   *statement
	restrictive bool
	expressions [][]token
}

func (f *fileState) createPolicy(s *statement, c *cursor) *refusal {
	if _, ok := c.object(); !ok || !c.words("on") {
		return refuse("unparseable", s, "unreadable CREATE POLICY")
	}
	name, ok := c.object()
	if !ok {
		return refuse("unparseable", s, "unreadable policy table")
	}
	table := f.tables[name.relation()]
	if table == nil {
		return refuse("object_not_created", s, "a policy on an existing table changes who reads or writes its rows")
	}
	p := policy{statement: s}
	for !c.done() {
		switch {
		case c.words("as", "restrictive"):
			p.restrictive = true
		case c.words("using"), c.words("with", "check"):
			expression, ok := c.group()
			if !ok {
				return refuse("unparseable", s, "unreadable policy expression")
			}
			if cast, found := castOutsideAllowlist(expression); found {
				return refuse("ddl_function", s, "PostgreSQL evaluates %s while it reads the policy; a policy casts only to built-in types", cast)
			}
			p.expressions = append(p.expressions, unwrap(expression))
		default:
			c.next()
		}
	}
	table.policies = append(table.policies, p)
	return nil
}

func (f *fileState) createTrigger(s *statement, c *cursor) *refusal {
	if _, ok := c.object(); !ok {
		return refuse("unparseable", s, "unreadable trigger name")
	}
	on := topWord(c.rest(), "on")
	if on < 0 {
		return refuse("unparseable", s, "unreadable CREATE TRIGGER")
	}
	c.at += on + 1
	table, ok := c.object()
	if !ok {
		return refuse("unparseable", s, "unreadable trigger table")
	}
	if f.tables[table.relation()] == nil {
		return refuse("object_not_created", s, "a trigger on an existing table changes what its writes do")
	}
	if cast, found := castOutsideAllowlist(c.rest()); found {
		return refuse("ddl_function", s, "PostgreSQL evaluates %s while it reads the trigger; a trigger casts only to built-in types", cast)
	}
	return nil
}

// tenantTablesIsolated enforces D-2026-10-22-02 on every new tenant table:
// row security enabled and forced, and every permissive policy filtering on a
// tenant column through a function of the verified context, never widened by
// a top-level OR. Restrictive policies only narrow.
func (f *fileState) tenantTablesIsolated() *refusal {
	for _, name := range f.order {
		table := f.tables[name]
		if len(table.tenant) == 0 {
			continue
		}
		if !table.rlsEnabled || !table.rlsForced {
			return refuse("tenant_table_without_rls", table.statement,
				"tenant table %s (column %s) needs ENABLE and FORCE ROW LEVEL SECURITY in the same migration", name, strings.Join(table.tenant, ", "))
		}
		permissive := 0
		for _, p := range table.policies {
			if p.restrictive {
				continue
			}
			permissive++
			if !isolating(p, table.tenant) {
				return refuse("tenant_policy", p.statement, "every permissive policy on tenant table %s filters on %s through a context function, without a top-level OR", name, strings.Join(table.tenant, ", "))
			}
		}
		if permissive == 0 {
			return refuse("tenant_table_without_rls", table.statement, "tenant table %s needs a policy on its tenant column in the same migration", name)
		}
	}
	return nil
}

// isolating requires each expression of a permissive policy to be a
// conjunction with one conjunct exactly "<tenant column> = <context call>":
// AND only narrows, so that conjunct bounds the whole expression.
func isolating(p policy, tenant []string) bool {
	if len(p.expressions) == 0 {
		return false
	}
	for _, expression := range p.expressions {
		// BETWEEN x AND y holds an AND that is not a conjunction.
		if topWord(expression, "or", "between") >= 0 {
			return false
		}
		filtered := false
		for _, conjunct := range splitTopWord(expression, "and") {
			filtered = filtered || tenantFilter(unwrap(conjunct), tenant)
		}
		if !filtered {
			return false
		}
	}
	return true
}

func tenantFilter(tokens []token, tenant []string) bool {
	equals := -1
	for i, t := range tokens {
		if t.isPunct("=") {
			if equals >= 0 {
				return false
			}
			equals = i
		}
	}
	if equals < 0 {
		return false
	}
	left, right := tokens[:equals], tokens[equals+1:]
	return tenantColumn(left, tenant) && contextCall(right, tenant) || tenantColumn(right, tenant) && contextCall(left, tenant)
}

func tenantColumn(tokens []token, tenant []string) bool {
	if len(tokens) == 3 && tokens[1].isPunct(".") {
		tokens = tokens[2:]
	}
	return len(tokens) == 1 && (tokens[0].kind == tokWord || tokens[0].kind == tokQuoted) && mentions(tokens, tenant)
}

// contextCall reads one function call, whose arguments do not name the tenant
// column, with optional casts: current_setting('app.tenant_id')::uuid.
func contextCall(tokens []token, tenant []string) bool {
	c := newCursor(tokens)
	name, ok := c.object()
	if !ok || len(name.parts) == 1 && callKeywords[name.parts[0]] {
		return false
	}
	arguments, ok := c.group()
	if !ok || mentions(arguments, tenant) {
		return false
	}
	for c.punct("::") {
		if _, ok := c.object(); !ok {
			return false
		}
	}
	return c.done()
}

func mentions(tokens []token, columns []string) bool {
	for _, t := range tokens {
		if t.kind != tokWord && t.kind != tokQuoted {
			continue
		}
		for _, column := range columns {
			if strings.EqualFold(t.text, column) {
				return true
			}
		}
	}
	return false
}
