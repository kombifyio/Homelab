package providerevidence

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

const (
	maxStatementBytes    = 1 << 20
	maxStatementRefBytes = 128
)

// ErrProviderStatementInvalid reports a provider statement that does not cover
// the order it is presented for.
var ErrProviderStatementInvalid = errors.New("providerevidence: the provider statement does not settle this order")

// ProviderStatement is the provider's own written answer that an order has
// ended without a server. An operator presents it where the provider has no API
// that says so. Only its digest, reference and time are kept: the text stays in
// the support case that Ref names.
type ProviderStatement struct {
	Ref      string    `json:"ref"`
	Text     string    `json:"text"`
	StatedAt time.Time `json:"stated_at"`
}

// SealedStatement is the durable, text-free form of an accepted statement.
type SealedStatement struct {
	Ref      string    `json:"ref"`
	Digest   string    `json:"digest"`
	StatedAt time.Time `json:"stated_at"`
}

// Seal accepts the statement only for the order that subject names at the
// provider, and only if it was made between notBefore and now. The digest
// proves which text was presented. Who wrote it, and that it says the order has
// ended without a server, is for the operator to check.
func (s *ProviderStatement) Seal(subject string, notBefore, now time.Time) (*SealedStatement, error) {
	refuse := func(format string, args ...any) (*SealedStatement, error) {
		return nil, fmt.Errorf("%w: "+format, append([]any{ErrProviderStatementInvalid}, args...)...)
	}
	if s == nil {
		return refuse("a written answer of the provider about %q is required", subject)
	}
	ref, statedAt := strings.TrimSpace(s.Ref), s.StatedAt.UTC().Truncate(time.Second)
	switch {
	case strings.TrimSpace(subject) == "":
		return refuse("the order has no name at the provider")
	case ref == "" || len(ref) > maxStatementRefBytes || strings.ContainsFunc(ref, func(r rune) bool { return r < ' ' || r == 0x7f }):
		return refuse("a support case reference of at most %d bytes is required", maxStatementRefBytes)
	case len(s.Text) > maxStatementBytes:
		return refuse("the text exceeds %d bytes", maxStatementBytes)
	case !namesSubject(s.Text, subject):
		return refuse("the text does not name %q", subject)
	case statedAt.Before(notBefore.UTC()):
		return refuse("it was made before %s, when the order could still run", notBefore.UTC().Format(time.RFC3339))
	case statedAt.After(now.UTC()):
		return refuse("it is dated in the future")
	}
	sum := sha256.Sum256([]byte(s.Text))
	return &SealedStatement{Ref: ref, Digest: digestPrefix + hex.EncodeToString(sum[:]), StatedAt: statedAt}, nil
}

// namesSubject finds subject as a whole token, so job 47188 is not found in
// 147188 or 47188-2.
func namesSubject(text, subject string) bool {
	return regexp.MustCompile(`(?:^|[^0-9A-Za-z_-])` + regexp.QuoteMeta(subject) + `(?:$|[^0-9A-Za-z_-])`).MatchString(text)
}

// statementTarget gives the statement a record of its own beside the absence
// evidence of the resource. That evidence must be collected after
// absence_pending began, and the first record of a binding is final. The
// cleanup readback leaves records with this suffix out.
func statementTarget(target providerexecutor.ResourceTarget) providerexecutor.ResourceTarget {
	target.BindingID += "-provider-statement"
	return target
}

// RecordStatement stores the statement that the target's order has ended, with
// the provider read that found no resource. It is no absence evidence for the
// target. The first record wins: the same statement may be recorded again,
// another one is refused.
func (r *Recorder) RecordStatement(
	ctx context.Context, command providerexecutor.Command, target providerexecutor.ResourceTarget,
	observed Observation, statement SealedStatement, operator string,
) error {
	if strings.TrimSpace(operator) == "" || statement.Digest == "" || statement.Ref == "" || statement.StatedAt.IsZero() {
		return fmt.Errorf("%w: operator and sealed statement are required", ErrProviderStatementInvalid)
	}
	observed.statement, observed.operator = &statement, strings.TrimSpace(operator)
	if _, err := r.Record(ctx, command, statementTarget(target), observed); err != nil {
		return err
	}
	stored, err := r.Statement(ctx, command, target)
	if err != nil {
		return err
	}
	if stored == nil || stored.Digest != statement.Digest || stored.Ref != statement.Ref || !stored.StatedAt.Equal(statement.StatedAt) {
		return fmt.Errorf("%w: other evidence is already recorded for this operation", ErrAbsenceObservationMismatch)
	}
	return nil
}

// Statement returns the provider statement recorded for exactly this command
// and target, or nil if there is none.
func (r *Recorder) Statement(
	ctx context.Context, command providerexecutor.Command, target providerexecutor.ResourceTarget,
) (*SealedStatement, error) {
	if r == nil || r.database == nil {
		return nil, ErrAbsenceObservationUnavailable
	}
	target = statementTarget(target)
	tx, err := r.database.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAbsenceObservationUnavailable, err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, scopeErr := tx.ExecContext(ctx, `SELECT set_config('app.tenant_id', $1, true)`, command.TenantID); scopeErr != nil {
		return nil, fmt.Errorf("%w: %v", ErrAbsenceObservationUnavailable, scopeErr)
	}
	stored, err := loadObservationTx(ctx, tx, command.TenantID,
		lookupRef("provider-evidence", evidenceHost, command.OperationID, target.BindingID))
	if errors.Is(err, ErrAbsenceObservationMissing) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return stored.statement(command, target)
}

// statement reads the statement back, bound to the command and the resource. A
// document changed around the immutability trigger no longer matches its digest.
func (s storedObservation) statement(
	command providerexecutor.Command, target providerexecutor.ResourceTarget,
) (*SealedStatement, error) {
	if s.SubjectHash != providerexecutor.ComputeEvidenceSubjectHash(command, target, providerexecutor.ObservationAbsent) ||
		s.NativeRefHash != providerexecutor.ComputeNativeRefHash(target.NativeRef) {
		return nil, fmt.Errorf("%w: stored observation binds a different command or resource", ErrAbsenceObservationMismatch)
	}
	pairs, err := decodeDocumentPairs(s.Document)
	if err != nil {
		return nil, err
	}
	fields := make(map[string]string, len(pairs))
	for _, pair := range pairs {
		fields[pair[0]] = pair[1]
	}
	if fields["provider_statement_digest"] == "" {
		return nil, nil
	}
	if documentDigest(pairs) != s.EvidenceDigest {
		return nil, fmt.Errorf("%w: stored document does not support its digest", ErrAbsenceObservationMismatch)
	}
	statedAt, err := time.Parse(time.RFC3339, fields["provider_statement_at"])
	if err != nil {
		return nil, fmt.Errorf("%w: stored statement has no time", ErrAbsenceObservationMismatch)
	}
	return &SealedStatement{
		Ref: fields["provider_statement_ref"], Digest: fields["provider_statement_digest"], StatedAt: statedAt.UTC(),
	}, nil
}
