// Package migrationclass is the one shared schema migration classifier of
// workspace CI-CD-PLATFORM-STANDARD.md §4.6 "Schema publication on merge"
// (D-2026-10-24-05). It decides whether a PostgreSQL migration is expand
// (running code survives it, so it may reach production on merge) or contract
// (it ships with the release).
//
// The allowlist is closed: a migration is expand only when every statement is
// one of the forms below. Anything unlisted or unreadable is contract, and so
// are non-SQL migrations and files carrying the marker
// "-- kombify:migration contract". Product rules (Rules.ExpandSuffix) can only
// narrow the list.
//
//   - CREATE TABLE of a new table (never IF NOT EXISTS, AS, PARTITION OF,
//     INHERITS or LIKE, never a pg_ name) whose name no earlier migration gives
//     a table, view, sequence, type or routine in any schema: a new table in a
//     schema earlier on the search path would shadow the existing one for
//     running code. A table with a tenant or user column
//     also enables and forces row level security in the same migration, and
//     each of its permissive policies holds the conjunct
//     "<tenant column> = <context function call>". Statements that only change
//     objects the same migration creates are part of creating them: indexes,
//     constraints, comments, row security, policies and triggers. Ownership,
//     renames, drops, partition attachment, inheritance and rows written
//     during the migration are not. Their expressions call only built-in pure
//     functions (pureFunctions) and cast only to built-in types, because
//     PostgreSQL plans some of them, and names compare exactly as written:
//     "x" and "public.x" can be different tables.
//   - ADD COLUMN on an existing table of a built-in type, nullable or with a
//     constant default, with no constraint, generated value, identity, serial
//     type, reference or collation, and never a tenant column: the table would
//     become a tenant table without row security. A second spelling of a table
//     the same migration creates ("public.x" for "x") is refused, because both
//     can name it.
//   - A named, non-unique CREATE INDEX CONCURRENTLY of plain columns, with a
//     predicate of column comparisons, alone in its file outside a
//     transaction (goose "-- +goose NO TRANSACTION", AI Platform
//     "-- kombify:migration no-transaction"); the verdict names the index for
//     the invalid-index readback.
//   - CREATE FUNCTION (never OR REPLACE, never SECURITY DEFINER, only LANGUAGE
//     sql or plpgsql) of a name that starts with the product's function prefix
//     (Rules.FunctionPrefix; without a valid one every new function is
//     contract) and that no earlier migration uses. PostgreSQL resolves a call
//     by argument types across every schema on the search path, so a new
//     function that shares a name with a built-in or extension function can
//     take over existing calls; the prefix keeps new names apart from them.
//   - Policies, triggers, comments and grants only on objects the same
//     migration creates; grants only on tables and schema-qualified functions
//     (with the argument types they were created with, when named), only to
//     the declared runtime roles, never PUBLIC, never WITH GRANT OPTION.
//   - One backfill UPDATE of an existing table that sets only columns the same
//     migration adds, to non-NULL values without a subquery, of the shape
//     UPDATE ONLY t SET c = <expr> WHERE c IS NULL AND ctid IN (SELECT ctid FROM ONLY t [WHERE <column comparisons>] [ORDER BY <columns>] LIMIT n)
//     with every set column guarded, n at most MaxBackfillBatch and only
//     unqualified columns in the subquery, so it cannot be correlated with the
//     updated row, calling only built-in pure functions and casting only to
//     built-in types. A backfill still fires the table's existing triggers,
//     rules and publications; the classifier cannot see them.
//   - At most one existing table per migration is changed, backfilled or
//     referenced by a foreign key of a new table, because each lock is held
//     until the migration commits and further lock waits would add up.
//   - SET LOCAL lock_timeout (1 ms to MaxLockTimeoutMillis) and SET LOCAL
//     statement_timeout (1 ms to MaxStatementTimeoutMillis), which every
//     transactional migration sets before its first other statement.
//
// Expressions cast and type literals ('x'::t, CAST, t 'x') only to built-in
// types, because a type's input or cast function runs when PostgreSQL reads
// the statement. Identifiers longer than PostgreSQL's 63 bytes are refused,
// and history names compare as PostgreSQL truncates them.
//
// The rules assume the migration role's search path keeps pg_catalog first,
// as PostgreSQL does unless a role or database setting lists it later, so an
// unqualified built-in name resolves to the built-in. An applied migration the
// classifier cannot read, or a non-SQL one, makes the history unknown, and
// every later function call, new function or new table is contract.
package migrationclass

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

// Version identifies the rule set; receipts carry it so a changed rule is
// visible in the evidence.
const Version = "2"

const (
	// MaxBackfillBatch bounds the rows one backfill UPDATE may touch.
	MaxBackfillBatch = 10000
	// MaxBackfills bounds the backfill UPDATEs of one migration; a larger
	// backfill is a series of migrations, each committing its batch.
	MaxBackfills = 1
	// MaxExistingTables bounds the existing tables one migration locks.
	MaxExistingTables = 1
	// MaxIdentifierBytes is PostgreSQL's identifier length (NAMEDATALEN - 1).
	MaxIdentifierBytes = 63
	// MaxLockTimeoutMillis bounds how long a migration may wait for a lock.
	MaxLockTimeoutMillis = 60_000
	// MaxStatementTimeoutMillis bounds how long one migration statement may run.
	MaxStatementTimeoutMillis = 900_000
)

// Class is the verdict of a migration.
type Class string

const (
	Expand   Class = "expand"
	Contract Class = "contract"
)

// Format names how a product's migration runner reads its files.
type Format string

const (
	// FormatGolangMigrate: NNN_name.up.sql files; down files never run forward.
	FormatGolangMigrate Format = "golang-migrate"
	// FormatGoose: NNN_name.sql with "-- +goose Up" and "-- +goose Down" sections
	// (pressly/goose v3 annotation rules), each file one transaction unless
	// "-- +goose NO TRANSACTION".
	FormatGoose Format = "goose"
	// FormatPlain: NNN_name.sql, the whole file runs as one transaction.
	FormatPlain Format = "plain"
)

// ParseFormat reads a format name.
func ParseFormat(name string) (Format, error) {
	switch format := Format(strings.ToLower(strings.TrimSpace(name))); format {
	case FormatGolangMigrate, FormatGoose, FormatPlain:
		return format, nil
	}
	return "", fmt.Errorf("unknown migration format %q (golang-migrate, goose, plain)", name)
}

// DefaultTenantColumns name the columns that make a new table a tenant or user
// table (D-2026-10-22-02). Rules.TenantColumns adds product names to them.
// Names compare without case, so a quoted variant still counts.
var DefaultTenantColumns = []string{
	"tenant_id", "org_id", "organization_id", "workspace_id", "account_id",
	"team_id", "user_id", "user_sub", "owner_id", "owner_sub", "member_id",
	"customer_id", "subject_id", "principal_id",
}

// Rules are one product's classifier settings. They can only narrow the
// shared allowlist.
type Rules struct {
	Format Format
	// RuntimeRoles are the only roles a grant may name, as PostgreSQL stores
	// them. Without any, every grant is contract.
	RuntimeRoles []string
	// TenantColumns are added to DefaultTenantColumns.
	TenantColumns []string
	// ExpandSuffix, when set, makes every file without this name suffix
	// contract (Homelab: ".additive.sql").
	ExpandSuffix string
	// FunctionPrefix is the product's own name prefix for new functions, for
	// example "paperwork_" (lower-case letters, digits and underscores, ending
	// in "_", at least 4 bytes, never "pg_"). No built-in or extension
	// function may start with it. Without a valid prefix every new function is
	// contract.
	FunctionPrefix string
}

var functionPrefixShape = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)*_$`)

// builtinFamilies are first name segments of PostgreSQL built-in functions
// (json_each, string_agg, regexp_replace, ...); a prefix starting with one of
// them would not keep new names apart.
var builtinFamilies = map[string]bool{}

func init() {
	for _, family := range strings.Fields(`pg json jsonb array string regexp date to ts lo has gen generate get set current is make
		range multirange row num txid uuid inet cidr interval justify quote query schema table var spg gin gist brin btree
		hash enum cash mxid cursor websearch phraseto plainto satisfies similar regr covar octet first last col obj clock
		trim text time timestamp timestamptz timetz binary convert format percentile percent dense cume xml network split
		starts tsvector tsquery statement transaction bit bool char int2 int4 int8 float4 float8 numeric macaddr macaddr8
		box line lseg path point polygon circle tid xid xid8 oid reg regclass regtype regproc any anyarray anyelement lower
		upper isempty bound area width height acl host bytea name money record trigger event internal cstring unknown void
		fdw tsm index heap sha224 sha256 sha384 sha512 md5 encode decode overlay ascii chr substring substr position ltrim
		rtrim btrim lpad rpad repeat replace reverse translate initcap concat left right length unistr parse unnest age now`) {
		builtinFamilies[family] = true
	}
}

// ValidFunctionPrefix reports whether prefix can keep new function names
// apart from built-in ones.
func ValidFunctionPrefix(prefix string) bool {
	return len(prefix) >= 4 && len(prefix) < MaxIdentifierBytes && functionPrefixShape.MatchString(prefix) &&
		!builtinFamilies[strings.SplitN(prefix, "_", 2)[0]]
}

// HistoryRelationPrefix marks a relation name in the history map Classify
// takes; a key without it is a routine name.
const HistoryRelationPrefix = "relation:"

// Migration is one file of a product's migration directory.
type Migration struct {
	// ID is the file name without its runner extension (.up.sql, .sql).
	ID string
	// Name is the file name.
	Name string
	// Version is the numeric prefix of the name.
	Version int64
	Body    []byte
	// SQL is false for a numbered migration the classifier cannot read as SQL
	// (a Go migration, a recipe step).
	SQL bool
}

// Verdict is the classification of one migration. A contract verdict names
// the first refused statement, its line and the rule it breaks.
type Verdict struct {
	ID            string   `json:"id"`
	File          string   `json:"file"`
	SHA256        string   `json:"sha256"`
	Class         Class    `json:"class"`
	Code          string   `json:"code,omitempty"`
	Reason        string   `json:"reason,omitempty"`
	Line          int      `json:"line,omitempty"`
	Statement     string   `json:"statement,omitempty"`
	IndexReadback []string `json:"index_readback,omitempty"`
}

// ClassifyAll classifies migrations in ledger order. Each migration sees the
// routine and relation names of all migrations before it, so CREATE FUNCTION
// and CREATE TABLE are expand only for a name that is new to the history.
func (r Rules) ClassifyAll(migrations []Migration) []Verdict {
	verdicts := make([]Verdict, 0, len(migrations))
	known := map[string]bool{}
	for _, migration := range migrations {
		verdicts = append(verdicts, r.Classify(migration, known))
		if known == nil {
			continue
		}
		if !migration.SQL {
			// A Go migration or a recipe step may create any routine or table.
			known = nil
			continue
		}
		routines, relations, complete := historyNames(string(migration.Body))
		if !complete {
			// An unreadable applied migration may define any routine, so every
			// later migration has an unknown history.
			known = nil
			continue
		}
		for _, name := range routines {
			known[name] = true
		}
		for _, name := range relations {
			known[HistoryRelationPrefix+name] = true
		}
	}
	return verdicts
}

// Classify classifies one migration. knownFunctions holds the routine names
// and, with HistoryRelationPrefix, the relation names of every earlier
// migration (lower-cased, truncated as PostgreSQL truncates identifiers); nil
// means the history is unknown, which makes any CREATE FUNCTION, CREATE TABLE
// and function call contract.
func (r Rules) Classify(migration Migration, knownFunctions map[string]bool) Verdict {
	sum := sha256.Sum256(migration.Body)
	verdict := Verdict{ID: migration.ID, File: migration.Name, SHA256: hex.EncodeToString(sum[:]), Class: Expand}
	readback, refused := r.classify(migration, knownFunctions)
	if refused != nil {
		verdict.Class = Contract
		verdict.Code = refused.code
		verdict.Reason = refused.reason
		verdict.Line = refused.line
		verdict.Statement = refused.statement
		return verdict
	}
	verdict.IndexReadback = readback
	return verdict
}

// Prefix splits verdicts in ledger order into the admitted prefix, the first
// refused migration (nil when all are expand) and the migrations held behind it.
func Prefix(verdicts []Verdict) (admitted []Verdict, refused *Verdict, held []Verdict) {
	for i := range verdicts {
		if verdicts[i].Class != Expand {
			return verdicts[:i], &verdicts[i], verdicts[i+1:]
		}
	}
	return verdicts, nil, nil
}

type refusal struct {
	code, reason, statement string
	line                    int
}

func refuse(code string, s *statement, format string, args ...any) *refusal {
	r := &refusal{code: code, reason: fmt.Sprintf(format, args...)}
	if s != nil {
		r.line = s.line
		r.statement = abbreviate(s.source)
	}
	return r
}
