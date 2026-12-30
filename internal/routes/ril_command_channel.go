package routes

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/kombifyio/homelab/pkg/httpx"
	rilaction "github.com/kombifyio/homelab/pkg/ril/actioncontract"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
	"github.com/kombifyio/homelab/pkg/ril/signals"
)

// Remediation is template on an installation that can send the card's command.
// Elsewhere the signal stays a notice: template still decides, because it also
// hands a repeated failure on, but no card comes of it.
func (c *ServiceActionCards) Remediation(template signals.RemediationTemplate) signals.RemediationTemplate {
	if !c.ChannelUnsupported {
		return template
	}
	return func(ctx context.Context, tx *sql.Tx, subject signals.RemediationSubject) (actions.ActionTemplate, bool, error) {
		_, _, err := template(ctx, tx, subject)
		return actions.ActionTemplate{}, false, err
	}
}

// newCardNeedsChannel answers with the channel before any other check of the
// card, so the caller does not read a reason that would pass.
func (h governedActionHandler) newCardNeedsChannel(next func(*httpx.Event) error) func(*httpx.Event) error {
	if !h.config.ChannelUnsupported {
		return next
	}
	return func(e *httpx.Event) error {
		if _, err := inventoryScopeFromEvent(e); err != nil {
			return writeGovernedActionError(e, err)
		}
		raw, err := io.ReadAll(http.MaxBytesReader(e.Response, e.Request.Body, rilaction.MaxRequestBytes))
		if err != nil {
			return writeGovernedActionError(e, errGovernedActionRequest)
		}
		var body createGovernedActionRequest
		if json.Unmarshal(raw, &body) == nil && primitives.IsExecutorBound(body.Action.Primitive.ID) {
			return refuseCommandChannel(e)
		}
		e.Request.Body = io.NopCloser(bytes.NewReader(raw))
		return next(e)
	}
}

// cardNeedsChannel refuses to decide or begin a waiting card whose command
// cannot be sent, for example one from before the servers were moved to gRPC.
// The card stays as it is: it can still be denied, and it can run once the
// servers are connected over HTTPS. A card that began keeps its own answer.
func (h governedActionHandler) cardNeedsChannel(next func(*httpx.Event) error) func(*httpx.Event) error {
	if !h.config.ChannelUnsupported {
		return next
	}
	return func(e *httpx.Event) error {
		scope, err := inventoryScopeFromEvent(e)
		if err != nil {
			return writeGovernedActionError(e, err)
		}
		card, err := h.config.Authority.Get(e.Request.Context(), scope.tenantID, scope.ownerID, strings.TrimSpace(e.Request.PathValue("cardId")))
		if err != nil {
			return writeGovernedActionError(e, err)
		}
		if card.Status != "awaiting_approval" || !primitives.IsExecutorBound(card.Template.Primitive.ID) {
			return next(e)
		}
		if err := h.authorizeCard(e.Request.Context(), scope, card); err != nil {
			return writeGovernedActionError(e, err)
		}
		return refuseCommandChannel(e)
	}
}
