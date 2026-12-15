package db

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kombifyio/homelab/internal/safeconv"
)

// ForwardMigrationArtifact identifies an embedded migration, never caller SQL.
type ForwardMigrationArtifact struct {
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
}

type ForwardBatchState struct {
	AppliedPrefix int                        `json:"applied_prefix"`
	Pending       []ForwardMigrationArtifact `json:"pending"`
	LedgerCount   int                        `json:"ledger_count"`
	EmbeddedCount int                        `json:"embedded_count"`
}

var ErrForwardBatchLedger = errors.New("forward batch ledger changed; inspect without replay")

// MigrateForwardBatch uses the normal runner's physical identity, advisory lock,
// timeouts and genesis guard. The exact pending batch commits in one transaction.
func (db *DB) MigrateForwardBatch(ctx context.Context, batch []ForwardMigrationArtifact, verify func(context.Context, *sql.Tx) error) error {
	if os.Getenv(EnvDatabaseMigrationMode) != "apply" || os.Getenv(EnvAllowDBGenesis) != "false" || verify == nil {
		return errors.New("forward batch requires explicit apply, no genesis and capability verification")
	}
	if _, err := forwardBatchBodies(batch); err != nil {
		return err
	}
	if err := requireForwardPhysicalPin(); err != nil {
		return err
	}
	return db.migrate(ctx, &forwardMigration{batch: append([]ForwardMigrationArtifact(nil), batch...), verify: verify})
}

type ForwardExpandResult struct {
	AppliedFrom int    `json:"applied_from"`
	AppliedEnd  int    `json:"applied_end"`
	Held        string `json:"held,omitempty"`
}

// MigrateForwardExpand keeps the exact full-tail admission and applies only
// the consecutive, classified pending expand prefix. A contract and every
// migration after it remain pending for the release path.
func (db *DB) MigrateForwardExpand(ctx context.Context, batch []ForwardMigrationArtifact) (ForwardExpandResult, error) {
	if os.Getenv(EnvDatabaseMigrationMode) != "apply" || os.Getenv(EnvAllowDBGenesis) != "false" {
		return ForwardExpandResult{}, errors.New("forward expand requires explicit apply and no genesis")
	}
	if _, err := forwardBatchBodies(batch); err != nil {
		return ForwardExpandResult{}, err
	}
	manifest, err := DeliveryForwardBatch()
	if err != nil {
		return ForwardExpandResult{}, err
	}
	if !slices.Equal(batch, manifest) {
		return ForwardExpandResult{}, errors.New("forward expand requires the complete embedded delivery manifest")
	}
	if err := requireForwardPhysicalPin(); err != nil {
		return ForwardExpandResult{}, err
	}
	forward := &forwardMigration{batch: append([]ForwardMigrationArtifact(nil), batch...), verify: verifyForwardExpandPosture, expandOnly: true}
	if err := db.migrate(ctx, forward); err != nil {
		return ForwardExpandResult{}, err
	}
	return forward.expandResult, nil
}

func forwardBatchBodies(batch []ForwardMigrationArtifact) ([][]byte, error) {
	if len(batch) == 0 {
		return nil, errors.New("empty forward batch")
	}
	bodies := make([][]byte, 0, len(batch))
	previous := ""
	for _, artifact := range batch {
		if path.Base(artifact.Version) != artifact.Version || artifact.Version <= previous || len(artifact.SHA256) != 64 {
			return nil, errors.New("ordered exact forward migration identities required")
		}
		body, err := migrationsFS.ReadFile(path.Join("migrations", artifact.Version))
		if err != nil {
			return nil, errors.New("forward migration not embedded")
		}
		// Git's canonical SQL is LF. Windows checkout conversion must not select
		// a different migration artifact or modify the shared source files.
		body = bytes.ReplaceAll(body, []byte("\r\n"), []byte("\n"))
		digest := sha256.Sum256(body)
		if hex.EncodeToString(digest[:]) != artifact.SHA256 {
			return nil, errors.New("forward migration artifact differs")
		}
		bodies = append(bodies, body)
		previous = artifact.Version
	}
	// The manifest is the entire ordered tail of this binary, not an arbitrary
	// set whose omitted migrations could be mistaken for a committed baseline.
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		return nil, err
	}
	tail := []string{}
	for _, entry := range entries {
		if !entry.IsDir() && entry.Name() >= batch[0].Version {
			tail = append(tail, entry.Name())
		}
	}
	if len(tail) != len(batch) {
		return nil, ErrForwardBatchLedger
	}
	for i, version := range tail {
		if version != batch[i].Version {
			return nil, ErrForwardBatchLedger
		}
	}
	return bodies, nil
}

type migrationLedgerReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func forwardBatchPrefix(ctx context.Context, q migrationLedgerReader, batch []ForwardMigrationArtifact) (int, error) {
	if _, err := forwardBatchBodies(batch); err != nil {
		return 0, err
	}
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		return 0, err
	}
	expected := map[string]bool{}
	for _, entry := range entries {
		if !entry.IsDir() {
			expected[entry.Name()] = true
		}
	}
	for _, artifact := range batch {
		delete(expected, artifact.Version)
	}
	if len(expected) == 0 {
		return 0, ErrForwardBatchLedger
	}
	rows, err := q.QueryContext(ctx, "SELECT version FROM schema_migrations ORDER BY version")
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	applied := []string{}
	for rows.Next() {
		var version string
		if err := rows.Scan(&version); err != nil {
			return 0, err
		}
		applied = append(applied, version)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	return compareForwardBatchLedger(expected, applied, batch)
}

func compareForwardBatchLedger(expected map[string]bool, applied []string, batch []ForwardMigrationArtifact) (int, error) {
	seen := map[string]bool{}
	for _, version := range applied {
		if seen[version] {
			return 0, ErrForwardBatchLedger
		}
		seen[version] = true
	}
	for version := range expected {
		if !seen[version] {
			return 0, ErrForwardBatchLedger
		}
		delete(seen, version)
	}
	prefix := 0
	for _, artifact := range batch {
		if !seen[artifact.Version] {
			break
		}
		prefix++
		delete(seen, artifact.Version)
	}
	// A newer deploy may already have applied migrations this binary does not
	// embed. Rows numbered above the batch pass; any other row is drift.
	newest, _ := migrationNumber(batch[len(batch)-1].Version)
	for version := range seen {
		if number, ok := migrationNumber(version); !ok || number <= newest || prefix != len(batch) {
			return 0, ErrForwardBatchLedger
		}
	}
	return prefix, nil
}

func requireForwardPhysicalPin() error {
	pin, pinned, err := ExpectedDatabaseIdentityFromEnv()
	if err != nil || !pinned || pin.SystemIdentifier == "" {
		return errors.New("forward batch requires the complete physical database pin")
	}
	return nil
}

// VerifyForwardBatch reads the same admission predicate without schema effects.
func (db *DB) VerifyForwardBatch(ctx context.Context, batch []ForwardMigrationArtifact) error {
	_, err := db.InspectForwardBatch(ctx, batch)
	return err
}

// InspectForwardBatch retains the actual, identity-qualified ledger admission
// used by the native operation receipt. No caller-supplied state selects SQL.
func (db *DB) InspectForwardBatch(ctx context.Context, batch []ForwardMigrationArtifact) (ForwardBatchState, error) {
	var state ForwardBatchState
	if err := requireForwardPhysicalPin(); err != nil {
		return state, err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return state, err
	}
	defer tx.Rollback()
	if err := VerifyExpectedDatabaseIdentity(ctx, tx); err != nil {
		return state, err
	}
	if err := verifyGenesisAllowed(ctx, tx); err != nil {
		return state, err
	}
	prefix, err := forwardBatchPrefix(ctx, tx, batch)
	if err != nil {
		return state, err
	}
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		return state, err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			state.EmbeddedCount++
		}
	}
	state.AppliedPrefix = prefix
	state.Pending = append([]ForwardMigrationArtifact{}, batch[prefix:]...)
	state.LedgerCount = state.EmbeddedCount - len(batch) + prefix
	return state, nil
}

// Production carries continuous short transactions on the tables a batch must
// hold exclusively (kombify-Techstack-qhrf: 168 and 173 create policies on
// servers, services, workers and the other inventory tables while 166 and 167
// already hold their own tables). One attempt therefore takes every existing
// table the pending bodies name before any migration SQL runs, in one sorted
// order, so no migration statement waits while it holds earlier exclusive
// locks. The first lock drains while the attempt holds nothing else, so that
// wait cannot be part of a cycle. Later locks wait only briefly, so a
// transaction queued behind an earlier lock that holds a later table costs a
// short wait and a rollback. A lock timeout or deadlock (either side may be the
// deadlock victim) rolls the whole attempt back, which releases every lock to
// the application, and the same batch is retried with backoff, with the
// refusing table moved to the front. The batch still commits in one transaction with
// its capabilities; a commit failure is never retried (inspect without replay).
//
// The candidates are the targets of statements, not every name: comments,
// string literals and dollar-quoted bodies (function and DO bodies, FOREACH
// lists, 'x'::regclass) are masked, and only the statement shapes in
// forwardStatementTargets name a table, each with the weakest mode it needs.
// What a masked body touches takes its own locks when it runs, bounded by the
// lock timeout (migration 223 named about 60 hot tables in bodies and lists; the
// ACCESS EXCLUSIVE prelock of all of them never succeeded and blocked readers
// for 180 s). A batch that still needs more than forwardAccessExclusiveBudget
// ACCESS EXCLUSIVE tables is refused before any lock is queued, unless a header
// line "-- forward-lock-budget: access-exclusive <n>" raises it.
//
// A table the pending bodies name only as a foreign-key target (REFERENCES t)
// is taken in SHARE ROW EXCLUSIVE mode, the mode CREATE TABLE and ADD FOREIGN
// KEY take on the referenced table, never ACCESS EXCLUSIVE (platform-zq7hnc).
// ACCESS EXCLUSIVE on techstack_tenants, granted or only queued, stopped the
// foreign-key check (FOR KEY SHARE, ROW SHARE) of every runtime insert into a
// tenant-owned table for the whole attempt; SHARE ROW EXCLUSIVE conflicts with
// no read and no foreign-key check, only with writes to that table itself and
// with maintenance on it (VACUUM, CREATE INDEX).
var (
	forwardPreLock          = true
	forwardDrainTimeout     = 8 * time.Second
	forwardLockTimeout      = 800 * time.Millisecond
	forwardStatementTimeout = 2 * time.Minute
	forwardPreLockLimit     = 15 * time.Second
	// ACCESS EXCLUSIVE tables one batch may prelock without a header.
	forwardAccessExclusiveBudget = 4
	// Migrations up to this number were written before the budget existed and
	// are pinned by sha256 in delivery_forward_manifest.json, so they cannot
	// carry the header: they keep their statement-aware locks but never count
	// against the budget, so a database catching up from an old schema still
	// upgrades. Every later migration is held to the budget.
	forwardLockBudgetSince = 223
	// Bounds only the retries after a lock timeout, not a running body.
	forwardRetryWindow           = 180 * time.Second
	forwardMaxAttempts           = 200
	forwardBackoffBase           = 100 * time.Millisecond
	forwardBackoffMax            = 2 * time.Second
	forwardRetryLog    io.Writer = os.Stderr
)

var errForwardPreLockLimit = errors.New("forward batch locks not acquired within the attempt limit")

// errForwardLockBudget refuses a batch for what it asks, so a retry cannot help.
var errForwardLockBudget = errors.New("forward batch refused: too many ACCESS EXCLUSIVE tables")

type forwardCommitError struct{ err error }

func (e forwardCommitError) Error() string { return "forward batch commit: " + e.err.Error() }
func (e forwardCommitError) Unwrap() error { return e.err }

// A server error alone does not prove rollback: a lost connection or failed
// ROLLBACK must never turn into an automatic replay.
var ErrForwardOutcomeUnknown = errors.New("forward batch outcome unknown; inspect without replay")
var ErrForwardLedgerSurvivedRollback = errors.New("forward batch ledger survived rollback; inspect without replay")

type forwardRolledBackError struct{ err error }

func (e forwardRolledBackError) Error() string { return e.err.Error() }
func (e forwardRolledBackError) Unwrap() error { return e.err }

func retryableForwardLock(err error) bool {
	var rolledBack forwardRolledBackError
	if !errors.As(err, &rolledBack) || errors.Is(err, ErrForwardOutcomeUnknown) {
		return false
	}
	var commit forwardCommitError
	if errors.As(err, &commit) {
		return false
	}
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "55P03" || pgErr.Code == "40P01")
}

var (
	sqlName = regexp.MustCompile(`"(?:[^"]|"")+"|[A-Za-z_][A-Za-z0-9_$]*`)
	// The header is read before the comment masking, which would hide it.
	forwardBudgetHeader = regexp.MustCompile(`(?mi)^[ \t]*--[ \t]*forward-lock-budget:[ \t]*access-exclusive[ \t]+([0-9]{1,6})[ \t]*\r?$`)
)

// forwardLockMode is a table-lock mode ordered by strength, weakest first. The
// batch takes, per table, the strongest mode any statement of it needs.
type forwardLockMode int

const (
	forwardLockNone forwardLockMode = iota
	forwardLockRowExclusive
	forwardLockShareUpdateExclusive
	forwardLockShare
	forwardLockShareRowExclusive
	forwardLockAccessExclusive
)

func (m forwardLockMode) sql() string {
	switch m {
	case forwardLockRowExclusive:
		return "ROW EXCLUSIVE"
	case forwardLockShareUpdateExclusive:
		return "SHARE UPDATE EXCLUSIVE"
	case forwardLockShare:
		return "SHARE"
	case forwardLockShareRowExclusive:
		return "SHARE ROW EXCLUSIVE"
	default:
		return "ACCESS EXCLUSIVE"
	}
}

// maskForwardSQL blanks comments and replaces every string literal (standard,
// escape-prefixed with backslash escapes, and dollar-quoted bodies) with an
// empty literal so no name or ';' inside them reaches the statement parser. Double-quoted
// identifiers stay. Function and DO bodies take their own locks when they run.
func maskForwardSQL(src string) string {
	var out strings.Builder
	n := len(src)
	isStart := func(c byte) bool { return c == '_' || c >= 0x80 || (c|0x20 >= 'a' && c|0x20 <= 'z') }
	isPart := func(c byte) bool { return isStart(c) || c == '$' || (c >= '0' && c <= '9') }
	skipString := func(i int, backslash bool) int {
		for j := i + 1; j < n; j++ {
			switch {
			case backslash && src[j] == '\\':
				j++
			case src[j] == '\'':
				if j+1 < n && src[j+1] == '\'' {
					j++
					continue
				}
				return j + 1
			}
		}
		return n
	}
	for i := 0; i < n; {
		c := src[i]
		switch {
		case c == '-' && i+1 < n && src[i+1] == '-':
			for i < n && src[i] != '\n' {
				i++
			}
			out.WriteByte(' ')
		case c == '/' && i+1 < n && src[i+1] == '*':
			depth := 1
			i += 2
			for i < n && depth > 0 {
				switch {
				case i+1 < n && src[i] == '/' && src[i+1] == '*':
					depth++
					i += 2
				case i+1 < n && src[i] == '*' && src[i+1] == '/':
					depth--
					i += 2
				default:
					i++
				}
			}
			out.WriteByte(' ')
		case c == '\'':
			i = skipString(i, false)
			out.WriteString("''")
		case c == '"':
			j := i + 1
			for j < n {
				if src[j] == '"' {
					if j+1 < n && src[j+1] == '"' {
						j += 2
						continue
					}
					j++
					break
				}
				j++
			}
			out.WriteString(src[i:j])
			i = j
		case isStart(c):
			j := i
			for j < n && isPart(src[j]) {
				j++
			}
			if j == i+1 && (c == 'e' || c == 'E') && j < n && src[j] == '\'' {
				i = skipString(j, true)
				out.WriteString("''")
				continue
			}
			out.WriteString(src[i:j])
			i = j
		case c == '$':
			j := i + 1
			if j < n && isStart(src[j]) {
				for j < n && isPart(src[j]) && src[j] != '$' {
					j++
				}
			}
			if j < n && src[j] == '$' {
				tag := src[i : j+1]
				if end := strings.Index(src[j+1:], tag); end >= 0 {
					i = j + 1 + end + len(tag)
				} else {
					i = n
				}
				out.WriteString("''")
				continue
			}
			out.WriteByte(c)
			i++
		default:
			out.WriteByte(c)
			i++
		}
	}
	return out.String()
}

type forwardToken struct {
	text       string
	start, end int
}

type forwardStatement struct {
	text   string
	tokens []forwardToken
}

func newForwardStatement(text string) forwardStatement {
	s := forwardStatement{text: text}
	for _, loc := range sqlName.FindAllStringIndex(text, -1) {
		s.tokens = append(s.tokens, forwardToken{text[loc[0]:loc[1]], loc[0], loc[1]})
	}
	return s
}

// word is the lower-cased keyword at token i; a quoted identifier or a missing
// token is "".
func (s forwardStatement) word(i int) string {
	if i < 0 || i >= len(s.tokens) || s.tokens[i].text[0] == '"' {
		return ""
	}
	return strings.ToLower(s.tokens[i].text)
}

func (s forwardStatement) gap(i int) string {
	if i < 0 || i+1 >= len(s.tokens) {
		return ""
	}
	return s.text[s.tokens[i].end:s.tokens[i+1].start]
}

// find returns the first token at or after from whose keyword is word, or -1.
func (s forwardStatement) find(from int, word string) int {
	for i := max(from, 0); i < len(s.tokens); i++ {
		if s.word(i) == word {
			return i
		}
	}
	return -1
}

// qualified reads a possibly schema-qualified name at token i and returns it as
// the candidate key plus the index of the token after it; a database prefix is
// dropped.
func (s forwardStatement) qualified(i int) (string, int, bool) {
	if i < 0 || i >= len(s.tokens) {
		return "", i, false
	}
	parts := []string{s.tokens[i].text}
	next := i + 1
	for next < len(s.tokens) && strings.TrimSpace(s.gap(next-1)) == "." {
		parts = append(parts, s.tokens[next].text)
		next++
	}
	return strings.Join(parts[max(len(parts)-2, 0):], "."), next, true
}

// nameList reads "[ONLY] name [*] [, ...]" from token i.
func (s forwardStatement) nameList(i int) []string {
	var names []string
	for {
		if s.word(i) == "only" {
			i++
		}
		name, next, ok := s.qualified(i)
		if !ok {
			return names
		}
		names = append(names, name)
		if strings.TrimSpace(strings.ReplaceAll(s.gap(next-1), "*", "")) != "," {
			return names
		}
		i = next
	}
}

// splitStatements cuts the masked text at ';' outside double-quoted identifiers.
func splitForwardStatements(masked string) []forwardStatement {
	var statements []forwardStatement
	start, quoted := 0, false
	for i := 0; i < len(masked); i++ {
		switch {
		case masked[i] == '"':
			quoted = !quoted
		case masked[i] == ';' && !quoted:
			statements = append(statements, newForwardStatement(masked[start:i]))
			start = i + 1
		}
	}
	return append(statements, newForwardStatement(masked[start:]))
}

// alterSubcommandMode is the lock one ALTER TABLE action needs; anything the
// list below does not name needs ACCESS EXCLUSIVE.
func alterSubcommandMode(action string) forwardLockMode {
	words := sqlName.FindAllString(action, -1)
	for i := range words {
		words[i] = strings.ToLower(words[i])
	}
	has := func(sequence ...string) bool {
		for i := 0; i+len(sequence) <= len(words); i++ {
			if slices.Equal(words[i:i+len(sequence)], sequence) {
				return true
			}
		}
		return false
	}
	switch {
	case len(words) == 0:
	case words[0] == "enable" || words[0] == "disable":
		if has("trigger") && (len(words) > 1 && words[1] == "trigger" || len(words) > 2 && words[2] == "trigger") {
			return forwardLockShareRowExclusive
		}
	case words[0] == "validate" && has("validate", "constraint"),
		words[0] == "cluster" && has("cluster", "on"),
		words[0] == "alter" && has("set", "statistics"):
		return forwardLockShareUpdateExclusive
	case words[0] == "set" && strings.HasPrefix(strings.TrimSpace(strings.TrimSpace(action)[len("set"):]), "("):
		// Only fillfactor, the toast and autovacuum parameters and parallel_workers
		// take SHARE UPDATE EXCLUSIVE; any other storage parameter takes ACCESS
		// EXCLUSIVE (PostgreSQL ALTER TABLE ... SET).
		if setParametersShareUpdate(action) {
			return forwardLockShareUpdateExclusive
		}
	case words[0] == "add" && has("foreign", "key"):
		return forwardLockShareRowExclusive
	}
	return forwardLockAccessExclusive
}

// setParametersShareUpdate reports whether every parameter of SET ( ... ) is
// one PostgreSQL changes under SHARE UPDATE EXCLUSIVE.
func setParametersShareUpdate(action string) bool {
	open, close := strings.Index(action, "("), strings.LastIndex(action, ")")
	if open < 0 || close <= open {
		return false
	}
	parameters := strings.Split(action[open+1:close], ",")
	for _, parameter := range parameters {
		name := strings.ToLower(strings.TrimSpace(strings.SplitN(parameter, "=", 2)[0]))
		if name != "fillfactor" && name != "parallel_workers" && !strings.HasPrefix(name, "autovacuum_") && !strings.HasPrefix(name, "toast.") {
			return false
		}
	}
	return len(parameters) > 0
}

// alterTableMode is the strongest mode over the comma-separated actions after
// the table name, split outside parentheses and quoted identifiers.
func alterTableMode(actions string) forwardLockMode {
	mode, depth, quoted, start := forwardLockNone, 0, false, 0
	flush := func(end int) {
		mode = max(mode, alterSubcommandMode(actions[start:end]))
		start = end + 1
	}
	for i := 0; i < len(actions); i++ {
		switch {
		case actions[i] == '"':
			quoted = !quoted
		case quoted:
		case actions[i] == '(':
			depth++
		case actions[i] == ')':
			depth--
		case actions[i] == ',' && depth == 0:
			flush(i)
		}
	}
	flush(len(actions))
	return mode
}

// forwardStatementTargets lists the tables one statement locks as it runs, each
// with the weakest mode that statement needs. Only the shapes below name a
// target; every other name (reads, calls, grants, new tables) names none.
func forwardStatementTargets(s forwardStatement) map[string]forwardLockMode {
	targets := map[string]forwardLockMode{}
	note := func(name string, mode forwardLockMode) {
		if name != "" {
			targets[name] = max(targets[name], mode)
		}
	}
	// onTarget notes the name after the first ON at or after from.
	onTarget := func(from int, mode forwardLockMode) {
		if on := s.find(from, "on"); on >= 0 {
			next := on + 1
			if s.word(next) == "only" {
				next++
			}
			name, _, _ := s.qualified(next)
			note(name, mode)
		}
	}
	skipIfExists := func(i int) int {
		if s.word(i) == "if" && s.word(i+1) == "exists" {
			return i + 2
		}
		return i
	}
	switch s.word(0) {
	case "alter":
		switch s.word(1) {
		case "table":
			i := skipIfExists(2)
			if s.word(i) == "only" {
				i++
			}
			if name, next, ok := s.qualified(i); ok {
				note(name, alterTableMode(s.text[s.tokens[next-1].end:]))
			}
		case "policy":
			onTarget(2, forwardLockAccessExclusive)
		}
	case "create":
		i := 1
		if s.word(i) == "or" && s.word(i+1) == "replace" {
			i += 2
		}
		if s.word(i) == "unique" || s.word(i) == "constraint" {
			i++
		}
		switch s.word(i) {
		case "index":
			onTarget(i+1, forwardLockShare)
		case "trigger":
			onTarget(i+1, forwardLockShareRowExclusive)
		case "policy":
			onTarget(i+1, forwardLockAccessExclusive)
		case "rule":
			// CREATE RULE name AS ON event TO table
			if on := s.find(i+1, "on"); on >= 0 {
				if to := s.find(on+1, "to"); to >= 0 {
					name, _, _ := s.qualified(to + 1)
					note(name, forwardLockAccessExclusive)
				}
			}
		}
	case "drop":
		switch s.word(1) {
		case "table":
			for _, name := range s.nameList(skipIfExists(2)) {
				note(name, forwardLockAccessExclusive)
			}
		case "trigger":
			onTarget(2, forwardLockShareRowExclusive)
		case "policy", "rule":
			onTarget(2, forwardLockAccessExclusive)
		}
	case "truncate":
		i := 1
		if s.word(i) == "table" {
			i++
		}
		for _, name := range s.nameList(i) {
			note(name, forwardLockAccessExclusive)
		}
	case "insert", "merge":
		if s.word(1) == "into" {
			i := 2
			if s.word(i) == "only" {
				i++
			}
			name, _, _ := s.qualified(i)
			note(name, forwardLockRowExclusive)
		}
	case "update", "delete":
		i := 1
		if s.word(0) == "delete" {
			if s.word(1) != "from" {
				break
			}
			i = 2
		}
		if s.word(i) == "only" {
			i++
		}
		name, _, _ := s.qualified(i)
		note(name, forwardLockRowExclusive)
	}
	// A foreign-key target takes SHARE ROW EXCLUSIVE, never ACCESS EXCLUSIVE
	// (platform-zq7hnc). GRANT REFERENCES ON t is a privilege, not a reference.
	if w := s.word(0); w != "grant" && w != "revoke" {
		for i := range s.tokens {
			if s.word(i) == "references" && s.word(i+1) != "on" {
				name, _, _ := s.qualified(i + 1)
				note(name, forwardLockShareRowExclusive)
			}
		}
	}
	return targets
}

// forwardLockTargets returns the lock candidates of the bodies, sorted, and per
// candidate the strongest mode any statement of the bodies needs. Comments,
// string literals and dollar-quoted bodies never contribute (they run later,
// take their own locks, and fail by the lock timeout if one is held).
func forwardLockTargets(bodies [][]byte) ([]string, map[string]forwardLockMode) {
	modes := map[string]forwardLockMode{}
	for _, body := range bodies {
		for _, statement := range splitForwardStatements(maskForwardSQL(string(body))) {
			for name, mode := range forwardStatementTargets(statement) {
				modes[name] = max(modes[name], mode)
			}
		}
	}
	names := make([]string, 0, len(modes))
	for name := range modes {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, modes
}

// forwardLeadingComments returns the leading block of a body: its blank and
// `--` comment lines before the first statement. A budget header is read only
// there, never from a line inside a function body, a literal or a block comment.
func forwardLeadingComments(body []byte) []byte {
	end := 0
	for end < len(body) {
		next := bytes.IndexByte(body[end:], '\n')
		line := body[end:]
		if next >= 0 {
			line = body[end : end+next+1]
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 && !bytes.HasPrefix(trimmed, []byte("--")) {
			break
		}
		end += len(line)
	}
	return body[:end]
}

// forwardLockBudget is the number of ACCESS EXCLUSIVE tables a batch may take:
// the default, raised by the largest "-- forward-lock-budget: access-exclusive
// <n>" header line of its bodies.
func forwardLockBudget(bodies [][]byte) int {
	budget := forwardAccessExclusiveBudget
	for _, body := range bodies {
		for _, match := range forwardBudgetHeader.FindAllSubmatch(forwardLeadingComments(body), -1) {
			if n, err := strconv.Atoi(string(match[1])); err == nil {
				budget = max(budget, n)
			}
		}
	}
	return budget
}

// forwardBudgetBodies returns the bodies the ACCESS EXCLUSIVE budget governs:
// those of migrations numbered above forwardLockBudgetSince. A version without
// a leading number counts as governed.
func forwardBudgetBodies(batch []ForwardMigrationArtifact, bodies [][]byte) [][]byte {
	governed := [][]byte{}
	for i, artifact := range batch {
		if i >= len(bodies) {
			break
		}
		if number, ok := migrationNumber(artifact.Version); ok && number <= forwardLockBudgetSince {
			continue
		}
		governed = append(governed, bodies[i])
	}
	return governed
}

// forwardLockBudgetCheck refuses, before any lock is queued, a batch that would
// queue more ACCESS EXCLUSIVE tables than its budget: each queued lock blocks
// every reader of its table behind the attempt (2026-12-10, migration 223).
func forwardLockBudgetCheck(modes map[string]forwardLockMode, budget int) error {
	exclusive := []string{}
	for table, mode := range modes {
		if mode == forwardLockAccessExclusive {
			exclusive = append(exclusive, table)
		}
	}
	if len(exclusive) <= budget {
		return nil
	}
	sort.Strings(exclusive)
	return fmt.Errorf("%w: %d tables need ACCESS EXCLUSIVE, the budget is %d (%s); split the migration so each hot table is altered on its own, "+
		"or, if the exclusive locks are intended, add the line \"-- forward-lock-budget: access-exclusive %d\" to the migration",
		errForwardLockBudget, len(exclusive), budget, strings.Join(exclusive, ", "), len(exclusive))
}

// forwardLockName folds one candidate the way the parser does: an unquoted
// name to lower case, a quoted one exactly.
func forwardLockName(token string) string {
	if len(token) >= 2 && token[0] == '"' && token[len(token)-1] == '"' {
		return strings.ReplaceAll(token[1:len(token)-1], `""`, `"`)
	}
	return strings.ToLower(token)
}

// forwardLockSet resolves the candidates in the catalog as the bodies would
// (a dotted pair in its schema, a single name along the search path) without
// a lookup that could raise, and keeps only tables the migration role may lock:
// a usable schema and UPDATE, DELETE or TRUNCATE. A name it may only read or
// grant never becomes a lock the old runner would not have taken.
// The second result holds the mode per resolved table: the strongest of every
// candidate that resolves to it.
func forwardLockSet(ctx context.Context, tx *sql.Tx, bodies [][]byte) ([]string, map[string]forwardLockMode, error) {
	schemas, names, modes := []string{}, []string{}, []int32{}
	candidates, candidateModes := forwardLockTargets(bodies)
	for _, candidate := range candidates {
		parts := sqlName.FindAllString(candidate, -1)
		switch len(parts) {
		case 1:
			schemas, names = append(schemas, ""), append(names, forwardLockName(parts[0]))
		case 2:
			schemas, names = append(schemas, forwardLockName(parts[0])), append(names, forwardLockName(parts[1]))
		default:
			continue
		}
		modes = append(modes, int32(candidateModes[candidate]))
	}
	if len(names) == 0 {
		return nil, nil, nil
	}
	rows, err := tx.QueryContext(ctx, `
		WITH candidate AS (
			SELECT * FROM unnest($1::text[], $2::text[], $3::int[]) AS candidate(schema_name, rel_name, lock_mode)
		), search AS (
			SELECT path.nspname, path.position
			FROM pg_catalog.unnest(pg_catalog.current_schemas(false)) WITH ORDINALITY AS path(nspname, position)
		), resolved AS (
			SELECT c.oid, k.lock_mode FROM candidate k
			JOIN pg_catalog.pg_namespace n ON n.nspname = k.schema_name
			JOIN pg_catalog.pg_class c ON c.relnamespace = n.oid AND c.relname = k.rel_name
			WHERE k.schema_name <> ''
			UNION
			SELECT (SELECT c.oid FROM search s
				JOIN pg_catalog.pg_namespace n ON n.nspname = s.nspname
				JOIN pg_catalog.pg_class c ON c.relnamespace = n.oid AND c.relname = k.rel_name
				ORDER BY s.position LIMIT 1), k.lock_mode
			FROM candidate k WHERE k.schema_name = ''
		)
		SELECT pg_catalog.format('%I.%I', n.nspname, c.relname), max(r.lock_mode)
		FROM resolved r
		JOIN pg_catalog.pg_class c ON c.oid = r.oid
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p') AND c.relname <> 'schema_migrations'
		  AND n.nspname NOT LIKE 'pg\_%' AND n.nspname <> 'information_schema'
		  AND pg_catalog.has_schema_privilege(n.oid, 'USAGE')
		  AND pg_catalog.has_table_privilege(c.oid, 'UPDATE, DELETE, TRUNCATE')
		GROUP BY 1
		ORDER BY 1`, schemas, names, modes)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	tables, resolved := []string{}, map[string]forwardLockMode{}
	for rows.Next() {
		var table string
		var mode int32
		if err := rows.Scan(&table, &mode); err != nil {
			return nil, nil, err
		}
		tables = append(tables, table)
		resolved[table] = forwardLockMode(mode)
	}
	return tables, resolved, rows.Err()
}

// forwardLockOrder keeps the sorted order and moves tables that refused an
// earlier attempt to the front, in the order they refused.
func forwardLockOrder(tables, first []string) []string {
	order := make([]string, 0, len(tables))
	for _, table := range first {
		if slices.Contains(tables, table) && !slices.Contains(order, table) {
			order = append(order, table)
		}
	}
	for _, table := range tables {
		if !slices.Contains(order, table) {
			order = append(order, table)
		}
	}
	return order
}

func forwardBackoff(attempt int) time.Duration {
	wait := forwardBackoffBase << min(attempt-1, 16)
	if wait <= 0 || wait > forwardBackoffMax {
		wait = forwardBackoffMax
	}
	return wait/2 + forwardJitter(wait/2+1)
}

// forwardJitter returns a value in [0, limit) from the system CSPRNG; it only
// spreads retries apart and carries no secret.
func forwardJitter(limit time.Duration) time.Duration {
	var b [8]byte
	_, _ = cryptorand.Read(b[:])
	return time.Duration(safeconv.Uint64ToInt64(binary.BigEndian.Uint64(b[:]) % safeconv.Int64ToUint64(int64(limit))))
}

func setForwardLockTimeout(ctx context.Context, tx *sql.Tx, timeout time.Duration) error {
	_, err := tx.ExecContext(ctx, "SELECT pg_catalog.set_config('lock_timeout', $1, true)", fmt.Sprintf("%dms", timeout.Milliseconds()))
	return err
}

func applyForwardBatch(ctx context.Context, conn *sql.Conn, forward *forwardMigration) error {
	batch, verify := forward.batch, forward.verify
	bodies, err := forwardBatchBodies(batch)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(forwardRetryWindow)
	var first []string
	for attempt := 1; ; attempt++ {
		refused, err := applyForwardBatchAttempt(ctx, conn, batch, bodies, verify, first, forward)
		if err == nil || !retryableForwardLock(err) {
			return err
		}
		wait := forwardBackoff(attempt)
		if attempt >= forwardMaxAttempts || time.Now().Add(wait+forwardPreLockLimit+forwardDrainTimeout).After(deadline) {
			return fmt.Errorf("forward batch refused its locks in %d attempts: %w", attempt, err)
		}
		if refused != "" && !slices.Contains(first, refused) {
			first = append(first, refused)
		}
		_, _ = fmt.Fprintf(forwardRetryLog, "forward batch attempt %d rolled back (%v); retrying in %s\n", attempt, err, wait.Round(time.Millisecond))
		select {
		case <-ctx.Done():
			return fmt.Errorf("forward batch retry stopped after %d attempts: %w", attempt, errors.Join(err, ctx.Err()))
		case <-time.After(wait):
		}
	}
}

// applyForwardBatchAttempt returns the table whose lock it lost, if any.
func applyForwardBatchAttempt(ctx context.Context, conn *sql.Conn, batch []ForwardMigrationArtifact, bodies [][]byte,
	verify func(context.Context, *sql.Tx) error, first []string, forward *forwardMigration) (refused string, resultErr error) {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return "", errors.Join(ErrForwardOutcomeUnknown, err)
	}
	var attempted []ForwardMigrationArtifact
	defer func() {
		rollbackErr := tx.Rollback()
		if resultErr == nil {
			return
		}
		resultErr = forwardAttemptOutcome(ctx, conn, attempted, resultErr, rollbackErr)
	}()
	if _, err := tx.ExecContext(ctx, "SELECT pg_catalog.set_config('statement_timeout', $1, true)", fmt.Sprintf("%dms", forwardStatementTimeout.Milliseconds())); err != nil {
		return "", err
	}
	if err := setForwardLockTimeout(ctx, tx, forwardLockTimeout); err != nil {
		return "", err
	}
	if forward.expandOnly {
		if err := qualifyForwardExpandTransaction(ctx, tx); err != nil {
			return "", err
		}
	}
	// Cooperating runners use the advisory lock; the table lock also excludes
	// another ledger writer between this admission and the atomic commit.
	if _, err := tx.ExecContext(ctx, "LOCK TABLE schema_migrations IN EXCLUSIVE MODE"); err != nil {
		return "", err
	}
	prefix, err := forwardBatchPrefix(ctx, tx, batch)
	if err != nil {
		return "", err
	}
	end := len(batch)
	if forward.expandOnly {
		end, err = embeddedForwardExpandLimit(batch, prefix)
		if err != nil {
			return "", err
		}
		if end == prefix {
			// A held or empty prefix still verifies posture. This callback is
			// fixed to the read-only expand verifier by MigrateForwardExpand.
			if err := verifyRequiredControlPlaneTables(ctx, tx); err != nil {
				return "", err
			}
			if err := verify(ctx, tx); err != nil {
				return "", err
			}
			forward.expandResult = forwardExpandResult(batch, prefix, end)
			return "", nil
		}
	}
	if forwardPreLock {
		// Acquire migration 222's cutover advisory lock before table prelocks
		// so hosted delivery matches Release 1a writers' lock order (advisory
		// lock -> table lock) and draining Release 1a pods never hit 40P01.
		for _, artifact := range batch[prefix:end] {
			if artifact.Version == "222_operator_self_disclosure_v2_cutover.sql" {
				if err := setForwardLockTimeout(ctx, tx, forwardDrainTimeout); err != nil {
					return "", err
				}
				if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(684022179318218)"); err != nil {
					return "", fmt.Errorf("forward advisory lock %s: %w", artifact.Version, err)
				}
				break
			}
		}
		tables, modes, err := forwardLockSet(ctx, tx, bodies[prefix:end])
		if err != nil {
			return "", err
		}
		if governed := forwardBudgetBodies(batch[prefix:end], bodies[prefix:end]); len(governed) > 0 {
			governedModes := modes
			if len(governed) != end-prefix {
				if _, governedModes, err = forwardLockSet(ctx, tx, governed); err != nil {
					return "", err
				}
			}
			if err := forwardLockBudgetCheck(governedModes, forwardLockBudget(governed)); err != nil {
				return "", err
			}
		}
		started := time.Now()
		for i, table := range forwardLockOrder(tables, first) {
			if time.Since(started) > forwardPreLockLimit {
				return table, errForwardPreLockLimit
			}
			timeout := forwardLockTimeout
			if i == 0 {
				timeout = forwardDrainTimeout
			}
			if err := setForwardLockTimeout(ctx, tx, timeout); err != nil {
				return "", err
			}
			mode := modes[table].sql()
			// The name is the catalog's own quoted identifier, never body text.
			if _, err := tx.ExecContext(ctx, "LOCK TABLE "+table+" IN "+mode+" MODE"); err != nil {
				return table, fmt.Errorf("forward lock %s: %w", table, err)
			}
		}
		// A body that sets no lock_timeout of its own still waits only briefly.
		if err := setForwardLockTimeout(ctx, tx, forwardLockTimeout); err != nil {
			return "", err
		}
	}
	for i, artifact := range batch[:end] {
		if i < prefix {
			continue // Never execute SQL or insert a ledger row for a committed prefix.
		}
		// Reset both limits for every file, including after posture verification
		// and a preceding migration's transaction-local settings.
		if _, err := tx.ExecContext(ctx, "SELECT pg_catalog.set_config('lock_timeout', $1, true), pg_catalog.set_config('statement_timeout', $2, true)", fmt.Sprintf("%dms", forwardLockTimeout.Milliseconds()), fmt.Sprintf("%dms", forwardStatementTimeout.Milliseconds())); err != nil {
			return "", err
		}
		attempted = append(attempted, artifact)
		if err := executePendingMigration(ctx, tx, artifact.Version, bodies[i]); err != nil {
			return "", fmt.Errorf("forward migration %s: %w", artifact.Version, err)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO schema_migrations(version) VALUES($1)", artifact.Version); err != nil {
			return "", err
		}
	}
	if err := verifyRequiredControlPlaneTables(ctx, tx); err != nil {
		return "", err
	}
	if err := verify(ctx, tx); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", forwardCommitError{err}
	}
	if forward.expandOnly {
		forward.expandResult = forwardExpandResult(batch, prefix, end)
	}
	return "", nil
}

func forwardExpandResult(batch []ForwardMigrationArtifact, prefix, end int) ForwardExpandResult {
	result := ForwardExpandResult{AppliedFrom: prefix, AppliedEnd: end}
	if end < len(batch) {
		result.Held = batch[end].Version
	}
	return result
}

// A successful rollback and an absent ledger are separate retry prerequisites.
func forwardAttemptOutcome(ctx context.Context, conn *sql.Conn, attempted []ForwardMigrationArtifact, attemptErr, rollbackErr error) error {
	var commit forwardCommitError
	if errors.As(attemptErr, &commit) || rollbackErr != nil {
		attemptErr = errors.Join(ErrForwardOutcomeUnknown, attemptErr, rollbackErr)
		return attemptErr
	}
	var serverError *pgconn.PgError
	if !errors.As(attemptErr, &serverError) {
		attemptErr = errors.Join(ErrForwardOutcomeUnknown, attemptErr)
		return attemptErr
	}
	for _, artifact := range attempted {
		var present bool
		if err := conn.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)", artifact.Version).Scan(&present); err != nil {
			attemptErr = errors.Join(ErrForwardOutcomeUnknown, attemptErr, err)
			return attemptErr
		}
		if present {
			attemptErr = errors.Join(ErrForwardLedgerSurvivedRollback, attemptErr)
			return attemptErr
		}
	}
	attemptErr = forwardRolledBackError{attemptErr}
	return attemptErr
}
