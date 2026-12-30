package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/providercontrol"
	"github.com/kombifyio/homelab/internal/providerevidence"
	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

const provisionReconcileUsage = "usage: homelab provision-reconcile discover|confirm|settle-job --tenant <tenant> --operation <operation id>\n" +
	"         [--confirm <text>] [--provider-statement <file> --statement-ref <support case> --stated-at <RFC 3339 time>]\n" +
	"  Settles one managed create whose outcome the provider never showed. No step can create or delete anything.\n" +
	"  discover    reads the provider and shows what is there and the name the order carries at the provider; an empty\n" +
	"              read is not recorded\n" +
	"  confirm     needs --confirm adopt-provision:<operation id>. Reads the provider again: one server is adopted. If\n" +
	"              there is none and its API cannot show that the order has ended, the provider's written answer is\n" +
	"              required. The slot and the create lock are released now or by the next decommission pass.\n" +
	"  settle-job  needs --confirm settle-create-job:<operation id> and the written answer. For a centron decommission\n" +
	"              that waits on a create job without a server (log line centron_create_outcome_unconfirmed). The next\n" +
	"              decommission passes read the provider again and then release the slot.\n" +
	"  The answer must name the order (discover) or the job number, and be younger than the time a build can take. Check\n" +
	"  yourself that the provider sent it and that it says the order has ended without a server: this is not read. Its\n" +
	"  digest, support case and time are stored, not its text: keep the original in the support case.\n" +
	"  Every step needs the migration owner in DATABASE_URL, KOMBIFY_EDITION and the provider credential bundles of the\n" +
	"  Homelab Runtime service. Tenant and operation are in its log line provider_control_manual_reconcile_required"

// provisionReconcileSubject is the operator identity recorded on the
// observation and the decision.
const provisionReconcileSubject = "operator:provision-reconcile"

type provisionReconcileArgs struct {
	action, tenant, operation, confirmation string
	statement                               *providerevidence.ProviderStatement
}

// provisionReconciler is the operator half of the provision resolution. It
// deliberately omits ResolveProvisionOperation, which decides in one step.
type provisionReconciler interface {
	DiscoverProvisionOperation(context.Context, providercontrol.ProvisionDiscoveryWorkflowRequest) (providercontrol.ProvisionDiscoveryWorkflowResult, error)
	CommitProvisionOperation(context.Context, providercontrol.ProvisionResolutionWorkflowRequest) (providercontrol.ProvisionResolutionWorkflowResult, error)
	SettleUnreadableCreate(context.Context, providercontrol.SettleUnreadableCreateRequest) (providercontrol.OperationRecord, error)
}

func runProvisionReconcile(ctx context.Context, args []string) error {
	parsed, err := parseProvisionReconcileArgs(args, os.Stderr)
	if err != nil {
		return err
	}
	// The same owner-only database and provider composition as the adopt step
	// of the tenant move.
	database, release, err := openManagedRuntimeRetenantDatabase(ctx)
	if err != nil {
		return fmt.Errorf("provision-reconcile: %w", err)
	}
	defer release()
	composed, err := composeManagedRuntimeRetenantControl(database)
	if err != nil {
		return fmt.Errorf("provision-reconcile: %w", err)
	}
	return reconcileProvision(ctx, composed.runtime, parsed, os.Stdout)
}

func reconcileProvision(ctx context.Context, runtime provisionReconciler, args provisionReconcileArgs, out io.Writer) error {
	switch args.action {
	case "settle-job":
		record, err := runtime.SettleUnreadableCreate(ctx, providercontrol.SettleUnreadableCreateRequest{
			TenantID: args.tenant, OperationID: args.operation, OperatorSubjectID: provisionReconcileSubject,
			Confirmation: args.confirmation, ProviderStatement: args.statement,
		})
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "PROVISION_RECONCILE_SETTLE_JOB tenant=%s operation=%s lease=%s status=%s phase=%s statement=recorded\n",
			args.tenant, args.operation, record.Command.LeaseID, record.Head.Status, record.Head.Phase)
		return err
	case "discover":
		result, err := runtime.DiscoverProvisionOperation(ctx, providercontrol.ProvisionDiscoveryWorkflowRequest{
			TenantID: args.tenant, OperationID: args.operation, OperatorSubjectID: provisionReconcileSubject,
		})
		if err != nil {
			return err
		}
		return printProvisionReconcile(out, "DISCOVER", args, "none", orNone(result.CorrelationName), result.Observation, result.Operation.Head)
	}
	result, err := runtime.CommitProvisionOperation(ctx, providercontrol.ProvisionResolutionWorkflowRequest{
		TenantID: args.tenant, OperationID: args.operation, OperatorSubjectID: provisionReconcileSubject,
		Confirmation: args.confirmation, ProviderStatement: args.statement,
	})
	if err != nil {
		return err
	}
	return printProvisionReconcile(out, "CONFIRM", args, string(result.Decision.Outcome), "none", result.Observation, result.Operation.Head)
}

func printProvisionReconcile(
	out io.Writer, step string, args provisionReconcileArgs, outcome, providerName string,
	observation providercontrol.ProvisionDiscoveryObservation, head providerexecutor.Receipt,
) error {
	_, err := fmt.Fprintf(out, "PROVISION_RECONCILE_%s tenant=%s operation=%s lease=%s candidates=%d outcome=%s provider_name=%s status=%s phase=%s\n",
		step, args.tenant, args.operation, observation.LeaseID, len(observation.Candidates), outcome, providerName, head.Status, head.Phase)
	return err
}

func parseProvisionReconcileArgs(args []string, stderr io.Writer) (provisionReconcileArgs, error) {
	usage := errors.New(provisionReconcileUsage)
	if len(args) == 0 || !slices.Contains([]string{"discover", "confirm", "settle-job"}, args[0]) {
		return provisionReconcileArgs{}, usage
	}
	flags := flag.NewFlagSet("provision-reconcile "+args[0], flag.ContinueOnError)
	flags.SetOutput(stderr)
	tenant := flags.String("tenant", "", "tenant of the operation")
	operation := flags.String("operation", "", "provider operation id")
	confirmation := flags.String("confirm", "", "exact confirmation of the step")
	statementFile := flags.String("provider-statement", "", "text file with the provider's written answer")
	statementRef := flags.String("statement-ref", "", "support case that holds the answer")
	statedAt := flags.String("stated-at", "", "time of the answer (RFC 3339)")
	if err := flags.Parse(args[1:]); err != nil {
		return provisionReconcileArgs{}, fmt.Errorf("%w\n%s", err, provisionReconcileUsage)
	}
	out := provisionReconcileArgs{
		action: args[0], tenant: strings.TrimSpace(*tenant), operation: strings.TrimSpace(*operation),
		confirmation: strings.TrimSpace(*confirmation),
	}
	if flags.NArg() != 0 || out.tenant == "" || out.operation == "" {
		return provisionReconcileArgs{}, usage
	}
	required := map[string]string{"confirm": "adopt-provision:", "settle-job": "settle-create-job:"}[out.action]
	if required != "" && out.confirmation != required+out.operation {
		return provisionReconcileArgs{}, fmt.Errorf("%s needs --confirm %s%s", out.action, required, out.operation)
	}
	if *statementFile == "" && *statementRef == "" && *statedAt == "" {
		return out, nil
	}
	var err error
	out.statement, err = readProviderStatement(*statementFile, *statementRef, *statedAt)
	return out, err
}

func readProviderStatement(path, ref, statedAt string) (*providerevidence.ProviderStatement, error) {
	at, err := time.Parse(time.RFC3339, strings.TrimSpace(statedAt))
	if err != nil {
		return nil, fmt.Errorf("--stated-at: %w", err)
	}
	file, err := os.Open(path) // #nosec G304 G703 -- the operator names the file to read.
	if err != nil {
		return nil, fmt.Errorf("--provider-statement: %w", err)
	}
	defer func() { _ = file.Close() }()
	// The size is checked when the statement is sealed.
	text, err := io.ReadAll(io.LimitReader(file, 2<<20))
	if err != nil {
		return nil, fmt.Errorf("--provider-statement: %w", err)
	}
	return &providerevidence.ProviderStatement{Ref: ref, Text: string(text), StatedAt: at}, nil
}
