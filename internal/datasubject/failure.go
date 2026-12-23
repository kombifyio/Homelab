package datasubject

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"regexp"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	contract "github.com/kombifyio/stackkits/contracts/datasubject"
)

// Failure reporting names where and why an execution did not finish without
// any personal data: no subject, subject ref, tenant id (a personal tenant
// embeds the subject) or row value. Postgres error messages and details can
// carry row values (and a RAISE can use any SQLSTATE), so only the SQLSTATE
// and the catalog names Postgres reports are used. A message is kept only
// when it is Postgres' own fixed object-naming text (safeMessage).

// safeMessage matches Postgres' own privilege and undefined-object messages,
// which name a catalog object and nothing else.
var safeMessage = regexp.MustCompile(`^(permission denied for (table|function|schema|sequence|relation|view) [A-Za-z0-9_."]+|(function|relation) [A-Za-z0-9_.()", ]+ does not exist)$`)

// failureReason is the receipt reason of a failed execution: the stage when
// it is known, otherwise the generic code.
func failureReason(err error) string {
	var staged *stageError
	if errors.As(err, &staged) {
		return "homelab_" + staged.stage + "_failed"
	}
	return reasonExecutionFailed
}

// failureClass is a short value-free class of err: pg_<SQLSTATE>, a known Go
// class, or go_<innermost type>.
func failureClass(err error) string {
	var pgErr *pgconn.PgError
	var connectErr *pgconn.ConnectError
	var netErr net.Error
	switch {
	case errors.As(err, &pgErr):
		return "pg_" + pgErr.Code
	case errors.Is(err, context.Canceled):
		return "context_canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "context_deadline"
	case errors.As(err, &connectErr):
		return "pg_connect"
	case errors.Is(err, driver.ErrBadConn), errors.Is(err, sql.ErrConnDone):
		return "sql_connection"
	case errors.Is(err, sql.ErrTxDone):
		return "sql_tx_done"
	case errors.As(err, &netErr):
		return "network"
	}
	inner := err
	for {
		next := errors.Unwrap(inner)
		if next == nil {
			break
		}
		inner = next
	}
	return "go_" + strings.TrimPrefix(fmt.Sprintf("%T", inner), "*")
}

// refusalReasons counts the fixed reason codes in err, "<code>:<count>" sorted
// by code. A decommission refusal joins one error per lease, and the join hides
// their types from failureClass. An error without a code counts under its
// value-free class.
func refusalReasons(err error) string {
	counts := map[string]int{}
	var walk func(error)
	walk = func(err error) {
		var coded interface{ RefusalReason() string }
		joined, isJoin := err.(interface{ Unwrap() []error })
		switch {
		case isJoin:
			for _, one := range joined.Unwrap() {
				walk(one)
			}
		case errors.As(err, &coded):
			counts[coded.RefusalReason()]++
		default:
			counts[failureClass(err)]++
		}
	}
	walk(err)
	out := make([]string, 0, len(counts))
	for code, n := range counts {
		out = append(out, fmt.Sprintf("%s:%d", code, n))
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

// failureFields are the value-free attributes of err, also used as Sentry tags.
func failureFields(err error) map[string]string {
	fields := map[string]string{"error_class": failureClass(err)}
	var staged *stageError
	if errors.As(err, &staged) {
		fields["stage"] = staged.stage
	}
	var incomplete *IncompleteError
	if errors.As(err, &incomplete) {
		fields["tables"] = strings.Join(incomplete.Tables, ",")
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		fields["sqlstate"] = pgErr.Code
		for key, value := range map[string]string{
			"pg_schema": pgErr.SchemaName, "pg_table": pgErr.TableName, "pg_column": pgErr.ColumnName,
			"pg_constraint": pgErr.ConstraintName, "pg_routine": pgErr.Routine,
		} {
			if value != "" {
				fields[key] = value
			}
		}
		if safeMessage.MatchString(pgErr.Message) {
			fields["pg_message"] = pgErr.Message
		}
	}
	return fields
}

// reportOutcome logs a blocked or failed execution and reports a failure or
// an incomplete erasure to Sentry, so a redelivery shows its cause. Other
// blocked reasons (live resources, retention unset, directory unwired) and a
// reset sent to the wrong product are expected states and are only logged.
func reportOutcome(ctx context.Context, requestID, kind string, state contract.ReceiptState, reason string, err error) {
	if err == nil {
		return
	}
	fields := failureFields(err)
	attrs := []any{"request_id", requestID, "kind", kind, "state", string(state), "reason", reason}
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		attrs = append(attrs, key, fields[key])
	}
	var incomplete *IncompleteError
	switch {
	case errors.As(err, &incomplete):
		slog.Warn("datasubject_execution_incomplete", attrs...)
		captureFailure(ctx, "warning", "datasubject execution incomplete: "+reason, requestID, kind, reason, fields)
	case state == contract.ReceiptBlocked:
		slog.Info("datasubject_execution_blocked", attrs...)
	case errors.Is(err, errWrongParticipant):
		slog.Info("datasubject_execution_refused", attrs...)
	default:
		slog.Error("datasubject_execution_failed", attrs...)
		captureFailure(ctx, "error", "datasubject execution failed: "+reason, requestID, kind, reason, fields)
	}
}
