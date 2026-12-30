package migrationclass

import "strconv"

// update admits a backfill of the shape
// UPDATE ONLY t SET c = <expr> WHERE c IS NULL AND ctid IN (SELECT ctid FROM ONLY t ... LIMIT n).
// ONLY keeps a ctid batch inside one table: partitions repeat ctids.
func (f *fileState) update(s *statement, c *cursor) *refusal {
	only := c.words("only")
	target, ok := c.object()
	if !ok {
		return refuse("unparseable", s, "unreadable UPDATE")
	}
	if refused := f.backfillTarget(s, target); refused != nil {
		return refused
	}
	alias := ""
	if !c.peekWord("set") {
		c.words("as")
		if alias, ok = canonicalPart(c.next()); !ok {
			return refuse("unparseable", s, "unreadable UPDATE")
		}
	}
	if !c.words("set") {
		return refuse("unparseable", s, "unreadable UPDATE")
	}
	rest := c.rest()
	if topWord(rest, "from", "returning") >= 0 {
		return refuse("backfill_shape", s, "a backfill takes no FROM or RETURNING clause")
	}
	if subqueries(rest) > 1 {
		return refuse("backfill_shape", s, "a backfill holds no subquery besides its ctid batch; another one could read, lock or copy other rows and tables")
	}
	where := topWord(rest, "where")
	if where < 0 {
		return refuse("backfill_unbounded", s, "a backfill needs WHERE <column> IS NULL AND <key> IN (SELECT <key> FROM <table> ... LIMIT n), n at most %d", MaxBackfillBatch)
	}
	assigned, refused := f.backfillColumns(s, target.relation(), rest[:where])
	if refused != nil {
		return refused
	}
	if refused := backfillWhere(s, target, alias, assigned, rest[where+1:]); refused != nil {
		return refused
	}
	if call, found := f.callOutsideAllowlist(rest); found {
		return refuse("backfill_function", s, "a backfill runs only built-in pure functions; %s could run any code", call)
	}
	if !only {
		return refuse("backfill_unbounded", s, "a backfill uses UPDATE ONLY, so a ctid batch never reaches partitions or child tables")
	}
	return nil
}

// backfillTarget admits the table of a backfill: an existing table, written
// as it is everywhere in the migration, in the migration's one backfill.
func (f *fileState) backfillTarget(s *statement, target objectName) *refusal {
	switch {
	case f.tables[target.relation()] != nil:
		return refuse("write_new_table", s, "writing rows during the migration runs defaults, checks and triggers; seed rows ship with the release")
	case f.respelled(target):
		return refuse("ambiguous_relation", s, "%s can name a table this migration creates", target.relation())
	}
	if f.backfills++; f.backfills > MaxBackfills {
		return refuse("backfill_unbounded", s, "a migration runs at most %d backfill batch; a larger backfill is a series of migrations, each committing its batch", MaxBackfills)
	}
	return f.lockExisting(s, target.relation())
}

func (f *fileState) backfillColumns(s *statement, table string, assignments []token) ([]string, *refusal) {
	var assigned []string
	for _, assignment := range splitTop(assignments) {
		if len(assignment) < 2 || !assignment[1].isPunct("=") {
			return nil, refuse("backfill_column", s, "a backfill sets single columns")
		}
		column, ok := canonicalPart(assignment[0])
		if !ok || !f.added[table][column] {
			return nil, refuse("backfill_column", s, "a backfill on an existing table sets only columns this migration adds; %s is not one", assignment[0].text)
		}
		if len(assignment) < 3 || assignment[2].is("null") {
			return nil, refuse("backfill_not_idempotent", s, "a backfill sets %s to a value, never NULL, so a second run skips the row", column)
		}
		assigned = append(assigned, column)
	}
	return assigned, nil
}

// backfillWhere requires every set column to be guarded by IS NULL, so a
// second run skips every row the first one set, and a ctid batch, since ctid
// is the one key that is unique without knowing the table.
func backfillWhere(s *statement, target objectName, alias string, assigned []string, clause []token) *refusal {
	if topWord(clause, "or", "between") >= 0 {
		return refuse("backfill_shape", s, "a backfill WHERE clause is a conjunction without OR or BETWEEN at its top level")
	}
	guarded, batch := map[string]bool{}, false
	for _, conjunct := range splitTopWord(clause, "and") {
		if column, ok := nullGuard(conjunct, target, alias); ok {
			guarded[column] = true
		}
		batch = batch || batchSubquery(conjunct, target, alias)
	}
	for _, column := range assigned {
		if !guarded[column] {
			return refuse("backfill_not_idempotent", s, "a backfill must skip rows it already set: WHERE %s IS NULL", column)
		}
	}
	if !batch {
		return refuse("backfill_unbounded", s, "a backfill bounds its batch with ctid IN (SELECT ctid FROM <table> ... LIMIT n), n at most %d", MaxBackfillBatch)
	}
	return nil
}

// columnRef reads a column optionally qualified by the target table or its
// alias.
func columnRef(c *cursor, target objectName, alias string) (string, bool) {
	first, ok := canonicalPart(c.next())
	if !ok || !c.punct(".") {
		return first, ok
	}
	column, ok := canonicalPart(c.next())
	return column, ok && (first == target.last() || first == alias)
}

func nullGuard(tokens []token, target objectName, alias string) (string, bool) {
	c := newCursor(unwrap(tokens))
	column, ok := columnRef(c, target, alias)
	return column, ok && c.words("is", "null") && c.done()
}

func batchSubquery(tokens []token, target objectName, alias string) bool {
	c := newCursor(unwrap(tokens))
	key, ok := columnRef(c, target, alias)
	if !ok || key != "ctid" || !c.words("in") {
		return false
	}
	inner, ok := c.group()
	if !ok || !c.done() {
		return false
	}
	sub := newCursor(inner)
	if !sub.words("select") {
		return false
	}
	selected, ok := canonicalPart(sub.next())
	if sub.punct(".") {
		selected, ok = canonicalPart(sub.next())
	}
	if !ok || selected != key || !sub.words("from", "only") {
		return false
	}
	from, ok := sub.object()
	return ok && from.relation() == target.relation() && batchTail(sub.rest())
}

// subqueries counts the subqueries at any depth: SELECT, and the forms
// without it, TABLE t and VALUES (...).
func subqueries(tokens []token) int {
	count := 0
	for _, t := range tokens {
		if t.is("select") || t.is("table") || t.is("values") {
			count++
		}
	}
	return count
}

// batchTail admits what follows FROM ONLY t in a batch subquery:
// [WHERE <column comparison> AND ...] [ORDER BY <column> [ASC|DESC] ...] LIMIT n [FOR UPDATE [SKIP LOCKED]].
// Its columns are unqualified and it holds no parenthesis, so it reads only
// the inner table and cannot be correlated with the updated row, which would
// apply its LIMIT once per row.
func batchTail(tokens []token) bool {
	if !limitTail(tokens) {
		return false
	}
	head := tokens[:topWord(tokens, "limit")]
	for _, t := range head {
		if t.isPunct(".") || opens(t) {
			return false
		}
	}
	c := newCursor(head)
	if c.words("where") {
		conditions := c.rest()
		if order := topWord(conditions, "order"); order >= 0 {
			conditions = conditions[:order]
		}
		if topWord(conditions, "or", "between") >= 0 {
			return false
		}
		for _, conjunct := range splitTopWord(conditions, "and") {
			if !columnComparison(conjunct) {
				return false
			}
		}
		c.at += len(conditions)
	}
	if c.words("order", "by") {
		return indexColumns(c.rest())
	}
	return c.done()
}

// limitTail requires the subquery to end with its own LIMIT n, optionally
// followed by FOR UPDATE [SKIP LOCKED].
func limitTail(tokens []token) bool {
	n := len(tokens)
	if n >= 2 && tokens[n-2].is("skip") && tokens[n-1].is("locked") {
		n -= 2
	}
	if n >= 2 && tokens[n-2].is("for") && tokens[n-1].is("update") {
		n -= 2
	}
	if n < 2 || topWord(tokens[:n], "limit") != n-2 || tokens[n-1].kind != tokNumber {
		return false
	}
	limit, err := strconv.Atoi(tokens[n-1].text)
	return err == nil && limit > 0 && limit <= MaxBackfillBatch
}

func (f *fileState) insert(s *statement, c *cursor) *refusal {
	table, ok := c.object()
	if !ok {
		return refuse("unparseable", s, "unreadable INSERT")
	}
	if f.tables[table.relation()] == nil {
		return refuse("write_existing_table", s, "writing rows into an existing table is not expand")
	}
	return refuse("write_new_table", s, "writing rows during the migration runs defaults, checks and triggers; seed rows ship with the release")
}
