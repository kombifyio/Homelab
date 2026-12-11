package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// ObserveSession writes into the same jobs receipts that typed server actions use.
// A server lock fences concurrent sessions across processes; no receipt is queued
// for a general job runner because only the authenticated terminal drives it.
type ObserveSessionRequest struct {
	TenantID, ServerID, StackID, Owner, Agent, OperationID, Phase, TargetDigest string
	Details                                                                     map[string]any
}

type ObserveSessionStore interface {
	ObserveSession(context.Context, ObserveSessionRequest) (map[string]any, error)
}

func (s *PostgresStore) ObserveSession(ctx context.Context, req ObserveSessionRequest) (map[string]any, error) {
	var result map[string]any
	err := s.withTenant(ctx, req.TenantID, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "observe:"+req.TenantID+":"+req.ServerID); err != nil {
			return err
		}
		now := time.Now().UTC()
		if req.Phase == "start" {
			if req.StackID == "" {
				return ErrConflict
			}
			if err := lockLiveStackTx(ctx, tx, req.TenantID, req.StackID); err != nil {
				return err
			}
			// A pre-dial admission is valid for 90 s and the host command for
			// at most 45 s. Retire only beyond both windows, under this lock.
			if _, err := tx.ExecContext(ctx, `UPDATE jobs SET state='failed',completed_at=$3,updated_at=$3,
              result_json=result_json || jsonb_build_object('outcome','timed_out','reason_code','terminal_interrupted','finished_at',$4)
              WHERE tenant_id=$1 AND type='agent-terminal.ssh' AND state='running' AND result_json->>'server_id'=$2 AND started_at <= $5`, req.TenantID, req.ServerID, now, now.Format(time.RFC3339Nano), now.Add(-3*time.Minute)); err != nil {
				return err
			}
			var busy bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE tenant_id=$1 AND type='agent-terminal.ssh' AND state='running' AND result_json->>'server_id'=$2 AND started_at > $3)`, req.TenantID, req.ServerID, now.Add(-3*time.Minute)).Scan(&busy); err != nil {
				return err
			}
			if busy {
				return ErrConflict
			}
			result = req.Details
			result["operation_id"], result["owner"], result["agent_instance"] = req.OperationID, req.Owner, req.Agent
			result["server_id"], result["tenant_id"], result["target_digest"] = req.ServerID, req.TenantID, req.TargetDigest
			result["started_at"], result["outcome"] = now.Format(time.RFC3339Nano), "started"
			raw, err := json.Marshal(result)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO jobs(id,tenant_id,stack_id,type,state,priority,progress,logs_json,payload_json,result_json,started_at,scheduled_for) VALUES($1,$2,NULLIF($3,''),'agent-terminal.ssh','running',0,0,'[]','{}',$4::jsonb,$5,$5)`, req.OperationID, req.TenantID, req.StackID, string(raw), now)
			return err
		}
		var raw string
		var state string
		if err := tx.QueryRowContext(ctx, `SELECT state,result_json::text FROM jobs WHERE tenant_id=$1 AND id=$2 AND type='agent-terminal.ssh' FOR UPDATE`, req.TenantID, req.OperationID).Scan(&state, &raw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		if json.Unmarshal([]byte(raw), &result) != nil || result["owner"] != req.Owner || result["agent_instance"] != req.Agent || result["server_id"] != req.ServerID {
			return ErrNotFound
		}
		if req.Phase == "finish" {
			if state != "running" {
				return nil
			}
			if req.Details["outcome"] == "succeeded" && (result["outcome"] != "signed" || result["signing_operation_id"] == nil || result["certificate_serial"] == nil) {
				return ErrConflict
			}
			for k, v := range req.Details {
				result[k] = v
			}
			result["finished_at"] = now.Format(time.RFC3339Nano)
			raw, err := json.Marshal(result)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `UPDATE jobs SET state='completed',progress=100,result_json=$3::jsonb,completed_at=$4,updated_at=$4 WHERE tenant_id=$1 AND id=$2`, req.TenantID, req.OperationID, string(raw), now)
			return err
		}
		startedText, ok := result["started_at"].(string)
		if !ok {
			return ErrConflict
		}
		started, err := time.Parse(time.RFC3339Nano, startedText)
		if err != nil || state != "running" || !now.Before(started.Add(90*time.Second)) || result["target_digest"] != req.TargetDigest {
			return ErrConflict
		}
		switch req.Phase {
		case "sign":
			if result["outcome"] != "started" {
				return ErrConflict
			}
			result["outcome"] = "signing"
		case "signed":
			if result["outcome"] != "signing" {
				return ErrConflict
			}
			result["outcome"] = "signed"
			for k, v := range req.Details {
				result[k] = v
			}
		case "check":
			if result["outcome"] != "signed" {
				return ErrConflict
			}
		default:
			return errors.New("observe session phase invalid")
		}
		encoded, err := json.Marshal(result)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE jobs SET result_json=$3::jsonb,updated_at=$4 WHERE tenant_id=$1 AND id=$2`, req.TenantID, req.OperationID, string(encoded), now)
		return err
	})
	return result, err
}
