package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/kombifyio/homelab/pkg/db"
)

const defaultTenantMoveUsage = "usage: homelab default-tenant-move plan|apply (--retired-by-run <run id> | --subjects-file <path> [--from-tenant <tenant>] | --all-real-owners) [--excluded-file <path>] [--expected-digest <sha256> --actor <who> --run <run id>]\n" +
	"  plan   (read only) resolves the persons, counts the rows of their stacks (live and soft-deleted), dependents and\n" +
	"         workers in the shared tenant `default` per table, counts every blocking row per reason and prints the\n" +
	"         plan digest\n" +
	"  apply  recomputes the plan under write locks, refuses unless it is unblocked and its digest equals\n" +
	"         --expected-digest, rewrites tenant_id to usr:<sub> in place in one transaction, refreshes the tenant\n" +
	"         projections and writes one audit row per person; a second apply moves nothing and prints rows_total=0\n" +
	"  Selection (exactly one, recorded in the audit with a digest of the subject list):\n" +
	"    --retired-by-run   every person whose `default` membership that containment run archived\n" +
	"    --subjects-file    the subjects listed in the file, one per line\n" +
	"    --all-real-owners  every real owner of a stack or worker in `default`; needs --excluded-file\n" +
	"  --from-tenant (with --subjects-file only) moves from one configured tenant instead of `default`: never org_* or\n" +
	"    usr:*, and a person who is a member there is refused.\n" +
	"  --excluded-file lists the shared test and demo subjects (one per line), which are never moved.\n" +
	"  Subjects are read from files only and never printed. The digest binds the rows' identities and blockers, not\n" +
	"  their contents; apply holds write locks on the moved tables while it runs, so run it in a quiet window.\n" +
	"  A live Guard (last_seen_at or the server-side updated_at within 5 minutes) moves only after\n" +
	"  `homelab guard-tenant-rebind stage` was acknowledged (commit it afterwards); any other worker moves with its\n" +
	"  stack and signs in again if its Guard returns.\n" +
	"  Runs as the owner of the stack tables (the migration role, or a member, which SET ROLEs to it) in DATABASE_URL.\n" +
	"  Prints counts only."

var defaultTenantMoveDigestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
var defaultTenantMoveRunPattern = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)

type defaultTenantMoveArgs struct {
	apply          bool
	mode           string
	fromTenant     string
	selector       []string
	excluded       []string
	expectedDigest string
	actor          string
	run            string
}

// runDefaultTenantMove is the governed move of real persons' stacks, their
// dependent rows and their workers from the shared fallback tenant `default`
// to usr:<sub> (incident platform-5oo7ft, platform-liod5u). The database
// routine of migration 223 holds the whole plan and apply; this command only
// opens the owner connection, picks the transaction mode and prints counts.
func runDefaultTenantMove(ctx context.Context, args []string) error {
	parsed, err := parseDefaultTenantMoveArgs(args, os.Stderr)
	if err != nil {
		return err
	}
	database, release, err := openDefaultTenantMoveDatabase(ctx)
	if err != nil {
		return err
	}
	defer release()
	result, err := defaultTenantMove(ctx, database.DB, parsed)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(os.Stdout, "HOMELAB_DEFAULT_TENANT_MOVE %s\n", result)
	return nil
}

// defaultTenantMove runs one plan or apply in one transaction and returns the
// routine's counts-only JSON. A plan runs READ ONLY.
func defaultTenantMove(ctx context.Context, database *sql.DB, args defaultTenantMoveArgs) (string, error) {
	tx, err := database.BeginTx(ctx, &sql.TxOptions{ReadOnly: !args.apply})
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	// The trigger gates admit only the owner of the stack tables itself; a
	// member login takes that role for this transaction only.
	var owner string
	var isOwner bool
	if err := tx.QueryRowContext(ctx, `
		SELECT role.rolname, role.rolname = current_user
		FROM pg_class AS relation JOIN pg_roles AS role ON role.oid = relation.relowner
		WHERE relation.oid = 'stacks'::regclass
	`).Scan(&owner, &isOwner); err != nil {
		return "", fmt.Errorf("read the owner of the stack tables: %w", err)
	}
	if !isOwner {
		if _, err := tx.ExecContext(ctx, "SET LOCAL ROLE "+pgx.Identifier{owner}.Sanitize()); err != nil {
			return "", fmt.Errorf("take the owner role of the stack tables: %w", err)
		}
	}
	var expected, actor, run sql.NullString
	if args.apply {
		expected = sql.NullString{String: args.expectedDigest, Valid: true}
		actor = sql.NullString{String: args.actor, Valid: true}
		run = sql.NullString{String: args.run, Valid: true}
	}
	selector, err := json.Marshal(nonNilStrings(args.selector))
	if err != nil {
		return "", err
	}
	excluded, err := json.Marshal(nonNilStrings(args.excluded))
	if err != nil {
		return "", err
	}
	var result string
	if err := tx.QueryRowContext(ctx, `
		SELECT homelab_default_tenant_move($1,
			ARRAY(SELECT jsonb_array_elements_text($2::jsonb)),
			ARRAY(SELECT jsonb_array_elements_text($3::jsonb)),
			$4, $5, $6, $7, $8)::text
	`, args.mode, string(selector), string(excluded), args.apply, expected, actor, run, args.fromTenant).Scan(&result); err != nil {
		return "", fmt.Errorf("default tenant move: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("default tenant move commit: %w", err)
	}
	return result, nil
}

func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func parseDefaultTenantMoveArgs(args []string, stderr io.Writer) (defaultTenantMoveArgs, error) {
	var out defaultTenantMoveArgs
	usage := errors.New(strings.TrimSuffix(defaultTenantMoveUsage, "\n"))
	if len(args) == 0 {
		return out, usage
	}
	switch args[0] {
	case "plan":
	case "apply":
		out.apply = true
	default:
		return out, usage
	}
	flags := flag.NewFlagSet("default-tenant-move "+args[0], flag.ContinueOnError)
	flags.SetOutput(stderr)
	retiredByRun := flags.String("retired-by-run", "", "containment run whose archived default memberships select the persons")
	subjectsFile := flags.String("subjects-file", "", "file with the subjects to move, one per line")
	allRealOwners := flags.Bool("all-real-owners", false, "every real owner of a stack or worker in default")
	fromTenant := flags.String("from-tenant", "default", "with --subjects-file: the configured source tenant (default: default)")
	excludedFile := flags.String("excluded-file", "", "file with the shared test and demo subjects, one per line")
	expected := flags.String("expected-digest", "", "apply: the plan digest the reviewed plan printed")
	actor := flags.String("actor", "", "apply: who runs the move (recorded in the audit row)")
	run := flags.String("run", "", "apply: the run id recorded in the audit row")
	if err := flags.Parse(args[1:]); err != nil {
		return out, fmt.Errorf("%w\n%s", err, defaultTenantMoveUsage)
	}
	if flags.NArg() != 0 {
		return out, usage
	}
	selections := 0
	if run := strings.TrimSpace(*retiredByRun); run != "" {
		selections++
		if !defaultTenantMoveRunPattern.MatchString(run) {
			return out, errors.New("--retired-by-run is not a run id")
		}
		out.mode, out.selector = "retired_by_run", []string{run}
	}
	if path := strings.TrimSpace(*subjectsFile); path != "" {
		selections++
		subjects, err := readDefaultTenantMoveSubjects(path, "subjects")
		if err != nil {
			return out, err
		}
		if len(subjects) == 0 {
			return out, errors.New("the subjects file lists no subject")
		}
		out.mode, out.selector = "subjects", subjects
	}
	if *allRealOwners {
		selections++
		out.mode = "all_real_owners"
	}
	if selections != 1 {
		return out, fmt.Errorf("select exactly one of --retired-by-run, --subjects-file or --all-real-owners\n%s", defaultTenantMoveUsage)
	}
	if path := strings.TrimSpace(*excludedFile); path != "" {
		excluded, err := readDefaultTenantMoveSubjects(path, "excluded subjects")
		if err != nil {
			return out, err
		}
		out.excluded = excluded
	}
	out.fromTenant = strings.TrimSpace(*fromTenant)
	if out.fromTenant == "" {
		out.fromTenant = "default"
	}
	if out.fromTenant != "default" && (out.mode != "subjects" ||
		strings.HasPrefix(out.fromTenant, "org_") || strings.HasPrefix(out.fromTenant, "usr:")) {
		return out, errors.New("--from-tenant other than default takes --subjects-file and is never an org_* or usr:* tenant")
	}
	if out.mode == "all_real_owners" && len(out.excluded) == 0 {
		return out, errors.New("--all-real-owners needs --excluded-file with the shared test and demo subjects")
	}
	if out.apply {
		out.expectedDigest, out.actor, out.run = strings.TrimSpace(*expected), strings.TrimSpace(*actor), strings.TrimSpace(*run)
		if !defaultTenantMoveDigestPattern.MatchString(out.expectedDigest) || out.actor == "" || out.run == "" {
			return out, fmt.Errorf("apply needs --expected-digest (the plan's), --actor and --run\n%s", defaultTenantMoveUsage)
		}
	}
	return out, nil
}

// readDefaultTenantMoveSubjects reads one subject per line. The subjects are
// never printed, not even in an error.
func readDefaultTenantMoveSubjects(path, what string) ([]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("the %s file could not be opened", what)
	}
	defer func() { _ = file.Close() }()
	var out []string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		if line := strings.TrimSpace(scanner.Text()); line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, line)
		}
	}
	if scanner.Err() != nil {
		return nil, fmt.Errorf("the %s file could not be read", what)
	}
	return out, nil
}

// openDefaultTenantMoveDatabase opens the installation database as given and
// admits only the owner of the stack tables (the migration role) or a member
// of it: the move reads every tenant's rows of the moved tables and writes the
// owner-only audit table.
func openDefaultTenantMoveDatabase(ctx context.Context) (*db.DB, func(), error) {
	cfg, err := db.ConfigFromEnv()
	if err != nil {
		return nil, nil, fmt.Errorf("default-tenant-move requires the installation database configuration: %w", err)
	}
	if cfg.Backend != db.StoreBackendPostgres {
		return nil, nil, fmt.Errorf("default-tenant-move works on the control-plane Postgres database: set %s", db.EnvDatabaseURL)
	}
	database, err := db.Open(cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("default-tenant-move could not open the installation database: %w", err)
	}
	release := func() { _ = database.Close() }
	if err := db.VerifyExpectedDatabaseIdentity(ctx, database.DB); err != nil {
		release()
		return nil, nil, fmt.Errorf("default-tenant-move database identity was not verified: %w", err)
	}
	var owner bool
	if err := database.DB.QueryRowContext(ctx, `
		SELECT pg_has_role(current_user, tableowner, 'MEMBER')
		FROM pg_tables WHERE schemaname = current_schema() AND tablename = 'stacks'
	`).Scan(&owner); err != nil || !owner {
		release()
		return nil, nil, errors.New("default-tenant-move must run as the owner of the stack tables (the migration role) or a member of it")
	}
	return database, release, nil
}
