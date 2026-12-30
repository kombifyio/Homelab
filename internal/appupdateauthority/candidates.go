package appupdateauthority

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
)

// A Candidate is only a routing hint. Reserve resolves the owner, policy,
// installed workload and release again under locks.
type Candidate struct {
	Target
	OwnerID string
}

type CandidatePage struct {
	Candidates    []Candidate
	NextServiceID string
}

const candidatePageSize = 16

// Candidates reads one tenant in service primary key order. Limit the page
// before checking the owner's hours. The cursor advances over closed ones too.
func (store PostgresStore) Candidates(ctx context.Context, tenant, afterServiceID string) (CandidatePage, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, err := tenantcontext.Begin(ctx, store.DB, &sql.TxOptions{ReadOnly: true}, tenant)
	if err != nil {
		return CandidatePage{}, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `
  SELECT w.owner_subject_id,s.stack_id,s.id,v.id,
   w.resources_json->'stackkits_update_behavior',statement_timestamp()
  `+automaticInstallations+`
   AND v.id > $2 ORDER BY v.id LIMIT $3`, tenant, afterServiceID, candidatePageSize+1)
	if err != nil {
		return CandidatePage{}, err
	}
	defer rows.Close()
	var page CandidatePage
	var last string
	for i := 0; rows.Next(); i++ {
		if i == candidatePageSize {
			page.NextServiceID = last
			break
		}
		var c Candidate
		var raw []byte
		var now time.Time
		c.TenantID = tenant
		if err := rows.Scan(&c.OwnerID, &c.StackID, &c.ServerID, &c.ServiceID, &raw, &now); err != nil {
			return CandidatePage{}, err
		}
		last = c.ServiceID
		var policy controlplane.WorkerStackKitsUpdateBehavior
		if c.OwnerID == "" || json.Unmarshal(raw, &policy) != nil {
			continue
		}
		if _, open := policy.ApplicationsOpen(now); open {
			page.Candidates = append(page.Candidates, c)
		}
	}
	if err := rows.Close(); err != nil {
		return CandidatePage{}, err
	}
	if err := rows.Err(); err != nil {
		return CandidatePage{}, err
	}
	if err := tx.Commit(); err != nil {
		return CandidatePage{}, err
	}
	return page, nil
}
