package main

import (
	"bufio"
	"net/http"
	"slices"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"

	"github.com/kombifyio/homelab/internal/datasubject"
	"github.com/kombifyio/homelab/internal/routes/stacks"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/diskcustody"
	"github.com/kombifyio/homelab/pkg/httpx"
)

const accountExportPath = "/api/v1/account/data-export"

// accountExportWrite is the time the whole answer may take to be sent, above the
// server's own limit for ordinary answers.
const accountExportWrite = 2 * time.Minute

// registerAccountExportRoute answers with everything Homelab keeps for the
// signed-in person. Cloud puts it into the archive of the account; a self-hosted
// owner reads it directly. Nobody but the person gets it: no agent, tool key or
// service, not even with the person's subject.
func registerAccountExportRoute(router *httpx.Router, deps routeDeps) {
	var exporter *datasubject.AccountExporter
	if deps.v2 != nil && deps.v2.db != nil && deps.v2.db.DB != nil {
		exporter = &datasubject.AccountExporter{DB: deps.v2.db.DB, Open: diskcustody.OpenContent}
	}
	router.GET(accountExportPath, func(e *httpx.Event) error {
		person := identity.FromContext(e.Request.Context())
		if person == nil || !person.IsAuthenticated() || person.UserID == "" {
			return httpx.Reject(e, http.StatusUnauthorized, ksapi.ErrCodeUnauthorized, "Sign in to get your data", nil)
		}
		if !stacks.OwnerInPerson(e, deps.startup.cfg.DeploymentMode) {
			return httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "Only you, signed in personally, can get your data",
				map[string]any{"reason_code": "account_export_person_only", "retryable": false})
		}
		unavailable := func(err error) error {
			if err != nil {
				deps.log.Error("account_export_failed", "error", err)
			}
			return httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Your data cannot be read right now",
				map[string]any{"reason_code": "account_export_unavailable", "retryable": true})
		}
		if exporter == nil {
			return unavailable(nil)
		}
		// The person is verified. Their homelabs may lie in several accounts, and
		// the login that serves pages sees only the one of this session.
		ctx := deps.v2.systemContext(e.Request.Context())
		principals, err := exporter.Principals(ctx, person.UserID)
		if err != nil {
			return unavailable(err)
		}
		if person.OrgID != "" && !slices.ContainsFunc(principals, func(p datasubject.Principal) bool { return p.TenantID == person.OrgID }) {
			principals = append(principals, datasubject.Principal{TenantID: person.OrgID, Subject: person.UserID})
		}
		_ = httpx.ExtendWriteDeadline(e.Response, accountExportWrite)
		e.Response.Header().Set("Content-Type", "application/json; charset=utf-8")
		e.Response.Header().Set("Cache-Control", "no-store")
		out := bufio.NewWriterSize(e.Response, 64<<10)
		if err := exporter.Write(ctx, principals, out); err != nil {
			// The document stays unfinished, so no reader takes it for complete.
			deps.log.Error("account_export_failed", "error", err)
		}
		return out.Flush()
	})
}
