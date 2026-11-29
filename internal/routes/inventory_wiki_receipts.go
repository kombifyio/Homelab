package routes

import (
	"context"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/wikisource"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/ril/actions"
)

type WikiCardReader interface {
	ListWikiCardFacts(context.Context, controlplane.InventoryReadScope, int) ([]actions.WikiCardFact, error)
}

type wikiJobReader interface {
	ListWikiJobFacts(context.Context, controlplane.InventoryReadScope, int) ([]controlplane.WikiJobFact, error)
	ListWikiRepairFacts(context.Context, controlplane.InventoryReadScope, int) ([]controlplane.WikiRepairFact, error)
}

func (w WikiReporter) receipts(ctx context.Context, scope controlplane.InventoryReadScope, inventory []controlplane.ServerRuntime, services []wikisource.Service) ([]wikisource.Receipt, error) {
	var receipts []wikisource.Receipt
	if reader, ok := w.app.read.(wikiJobReader); ok {
		jobs, err := reader.ListWikiJobFacts(ctx, scope, wikisource.MaxReceipts)
		if err != nil {
			return nil, err
		}
		for _, fact := range jobs {
			action, result := wikiJobOutcome(fact)
			receipt := wikiReceipt(fact.ID, action, fact.Actor, result, wikiJobServer(fact, inventory), fact.CompletedAt)
			if action == "application_update" {
				receipt.PriorVersion = wikiReceiptVersion(fact.PriorVersion)
				receipt.TargetVersion = wikiReceiptVersion(fact.TargetVersion)
			}
			wikiReceiptService(&receipt, services, fact.ServiceID, fact.ServiceKey)
			receipts = append(receipts, receipt)
		}
		repairs, err := reader.ListWikiRepairFacts(ctx, scope, wikisource.MaxReceipts)
		if err != nil {
			return nil, err
		}
		for _, fact := range repairs {
			result := "failed"
			switch fact.Status {
			case "succeeded":
				result = "completed"
			case "manual_required", "blocked":
				result = "refused"
			case "expired", "outcome_unknown":
				result = "unresolved"
			}
			receipts = append(receipts, wikiReceipt("repair-"+fact.ID, "security_repair", fact.Actor, result, fact.ServerID, fact.CompletedAt))
		}
	}
	if w.cards != nil {
		cards, err := w.cards.ListWikiCardFacts(ctx, scope, wikisource.MaxReceipts)
		if err != nil {
			return nil, err
		}
		for _, fact := range cards {
			action, result := wikiCardOutcome(fact)
			receipt := wikiReceipt("card-"+fact.ID, action, fact.Actor, result, fact.ServerID, fact.CompletedAt)
			if key, ok := strings.CutPrefix(fact.ServiceRef, "object:service/"); ok {
				wikiReceiptService(&receipt, services, "", key)
			}
			receipts = append(receipts, receipt)
		}
	}
	return receipts, nil
}

func wikiReceipt(id, action, actor, result, server string, at time.Time) wikisource.Receipt {
	if !wikiReceiptActorPattern.MatchString(actor) {
		actor = ""
	} else if _, err := netip.ParseAddr(actor); err == nil {
		actor = ""
	}
	return wikisource.Receipt{ID: id, Action: action, Actor: actor, Result: result, ServerID: server, At: at.UTC().Format(time.RFC3339)}
}

var (
	wikiReceiptActorPattern   = regexp.MustCompile(`^[a-zA-Z0-9_:-][a-zA-Z0-9_|:-]{0,255}$`)
	wikiReceiptVersionPattern = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`)
)

func wikiReceiptVersion(version string) string {
	if len(version) <= 96 && wikiReceiptVersionPattern.MatchString(version) {
		return version
	}
	return ""
}

func wikiJobServer(fact controlplane.WikiJobFact, inventory []controlplane.ServerRuntime) string {
	var match string
	for _, server := range inventory {
		if server.StackID != fact.StackID {
			continue
		}
		if fact.NodeID != "" && fact.NodeID != server.ID && fact.NodeID != server.NodeID {
			continue
		}
		if fact.AgentID != "" && fact.AgentID != server.WorkerID {
			continue
		}
		if match != "" {
			return ""
		}
		match = server.ID
	}
	return match
}

func wikiReceiptService(receipt *wikisource.Receipt, services []wikisource.Service, id, key string) {
	for _, service := range services {
		if receipt.ServerID != service.ServerID || (id != "" && id != service.ID) || (id == "" && (key == "" || key != service.Key)) {
			continue
		}
		receipt.ServiceID, receipt.ServiceKey, receipt.ServiceName = service.ID, service.Key, service.Name
		return
	}
}

func wikiJobOutcome(fact controlplane.WikiJobFact) (string, string) {
	action := fact.Operation
	switch fact.Type {
	case "backup":
		action = "backup_run"
	case "workload_relocation":
		action = "workload_relocation"
	default:
		switch action {
		case "service_start":
			action = "start"
		case "service_stop":
			action = "stop"
		case "service_restart":
			action = "restart"
		}
	}
	switch fact.Outcome {
	case "returned_to_previous_release", "rolled_back":
		return action, "rolled_back"
	case "failed", "rollback_failed", "refused", "aborted":
		return action, fact.Outcome
	case "preflight_failed", "finalize_failed":
		return action, "failed"
	case "finalized":
		// An accepted application update: its retained data is removed.
		return action, "completed"
	case "destination_verification_required", "unresolved":
		return action, "unresolved"
	}
	switch {
	case fact.State == "canceled":
		return action, "aborted"
	case fact.State == "failed":
		return action, "failed"
	case fact.State == "completed" && (fact.Outcome == "updated" || fact.Outcome == "moved"):
		return action, fact.Outcome
	case action == "workload_relocation" || action == "upgrade" || action == "application_update":
		return action, "unresolved"
	default:
		return action, "completed"
	}
}

func wikiCardOutcome(fact actions.WikiCardFact) (string, string) {
	action := map[string]string{"start-service": "start", "stop-service": "stop", "restart-service": "restart", "update-service": "upgrade", "run-backup": "backup_run"}[fact.Primitive]
	switch {
	case fact.ReturnedToPreviousRelease:
		return action, "rolled_back"
	case fact.RollbackFailed:
		return action, "rollback_failed"
	case fact.Status == "failed":
		return action, "failed"
	case fact.MissingEvidence:
		return action, "unresolved"
	case action == "upgrade":
		return action, "updated"
	default:
		return action, "completed"
	}
}
