package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PostgresStageStore persists stage sessions in the 0030 studio.* ledgers. The
// schema is owned by the World migrations package (never created here) and is
// protected by the ENABLE ALWAYS world_handoff_gate writer trigger.
type PostgresStageStore struct {
	db *pgxpool.Pool
}

func NewPostgresStageStore(db *pgxpool.Pool) *PostgresStageStore { return &PostgresStageStore{db: db} }

const stageSessionColumns = `organization_id,project_id,session_id,set_revision_id,idempotency_key,input_digest,requested_by,runtime_slot,state,generation,run_nonce,
resources_allocated,never_allocated,lease_id,fencing_token,lease_version,lease_state,gpu_uuids,lease_granted_at,bound_at,pod_uid,container_id,boot_id,
command_seq,enhancer_revision,seat_generation,idle_timeout_sec,last_activity_at,sealing_reason,sealing_started_at,failure_reason,cleanup_receipt,control,created_at,updated_at`

func nullText(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nullInt(v int64) *int64 {
	if v == 0 {
		return nil
	}
	return &v
}

func derefText(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func derefInt(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

func scanStageSession(row pgx.Row) (StageSession, error) {
	var s StageSession
	var leaseID, leaseState, podUID, containerID, bootID, sealingReason, failureReason *string
	var fencing, leaseVersion *int64
	var cleanup, control []byte
	err := row.Scan(&s.OrganizationID, &s.ProjectID, &s.SessionID, &s.SetRevisionID, &s.IdempotencyKey, &s.InputDigest, &s.RequestedBy, &s.RuntimeSlot, &s.State, &s.Generation, &s.RunNonce,
		&s.ResourcesAllocated, &s.NeverAllocated, &leaseID, &fencing, &leaseVersion, &leaseState, &s.GPUUUIDs, &s.LeaseGrantedAt, &s.BoundAt, &podUID, &containerID, &bootID,
		&s.CommandSeq, &s.EnhancerRevision, &s.SeatGeneration, &s.IdleTimeoutSec, &s.LastActivityAt, &sealingReason, &s.SealingStartedAt, &failureReason, &cleanup, &control, &s.CreatedAt, &s.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return StageSession{}, errStageNotFound
	}
	if err != nil {
		return StageSession{}, err
	}
	s.LeaseID, s.LeaseState, s.PodUID, s.ContainerID, s.BootID = derefText(leaseID), derefText(leaseState), derefText(podUID), derefText(containerID), derefText(bootID)
	s.SealingReason, s.FailureReason = derefText(sealingReason), derefText(failureReason)
	s.FencingToken, s.LeaseVersion = derefInt(fencing), derefInt(leaseVersion)
	if len(cleanup) > 0 {
		s.CleanupReceipt = json.RawMessage(cleanup)
	}
	if err := json.Unmarshal(control, &s.Control); err != nil {
		return StageSession{}, fmt.Errorf("%w: control document unreadable", errStageInvalidStorage)
	}
	if s.GPUUUIDs == nil {
		s.GPUUUIDs = []string{}
	}
	return s, nil
}

// mapStagePGError converts constraint violations into stable stage errors.
func mapStagePGError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case pgErr.Code == "23505" && pgErr.ConstraintName == "world_stage_sessions_one_active_per_slot":
			return errStageRuntimeBusy
		case pgErr.Code == "23505":
			return errStageIdemConflict
		case pgErr.Code == "55000":
			return stageErr(503, "WRITER_CLOSED", "world business writer gate is closed")
		case pgErr.Code == "23514" || pgErr.Code == "23503":
			return fmt.Errorf("%w: %s", errStageInvalidStorage, pgErr.Message)
		}
	}
	return err
}

func (p *PostgresStageStore) inTx(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := p.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	if err := fn(tx); err != nil {
		return mapStagePGError(err)
	}
	return mapStagePGError(tx.Commit(ctx))
}

// lockSlotThenSession acquires the fixed lock order for an existing session.
func lockSlotThenSession(ctx context.Context, tx pgx.Tx, orgID, projectID, sessionID string) (StageSession, error) {
	var slot string
	err := tx.QueryRow(ctx, `SELECT runtime_slot FROM studio.world_stage_sessions WHERE organization_id=$1 AND project_id=$2 AND session_id=$3`, orgID, projectID, sessionID).Scan(&slot)
	if errors.Is(err, pgx.ErrNoRows) {
		return StageSession{}, errStageNotFound
	}
	if err != nil {
		return StageSession{}, err
	}
	if _, err = tx.Exec(ctx, `SELECT 1 FROM studio.world_stage_runtime_slots WHERE slot_id=$1 FOR UPDATE`, slot); err != nil {
		return StageSession{}, err
	}
	return scanStageSession(tx.QueryRow(ctx, `SELECT `+stageSessionColumns+` FROM studio.world_stage_sessions WHERE organization_id=$1 AND project_id=$2 AND session_id=$3 FOR UPDATE`, orgID, projectID, sessionID))
}

func writeStageSession(ctx context.Context, tx pgx.Tx, old, next StageSession) error {
	if err := validateStageUpdate(old, next); err != nil {
		return err
	}
	control, err := json.Marshal(next.Control)
	if err != nil {
		return err
	}
	var cleanup any
	if len(next.CleanupReceipt) > 0 {
		cleanup = []byte(next.CleanupReceipt)
	}
	_, err = tx.Exec(ctx, `UPDATE studio.world_stage_sessions SET state=$4,generation=$5,resources_allocated=$6,never_allocated=$7,lease_id=$8,fencing_token=$9,lease_version=$10,lease_state=$11,gpu_uuids=$12,
lease_granted_at=$13,bound_at=$14,pod_uid=$15,container_id=$16,boot_id=$17,command_seq=$18,enhancer_revision=$19,seat_generation=$20,idle_timeout_sec=$21,last_activity_at=$22,
sealing_reason=$23,sealing_started_at=$24,failure_reason=$25,cleanup_receipt=$26,control=$27
WHERE organization_id=$1 AND project_id=$2 AND session_id=$3`,
		next.OrganizationID, next.ProjectID, next.SessionID, next.State, next.Generation, next.ResourcesAllocated, next.NeverAllocated, nullText(next.LeaseID), nullInt(next.FencingToken), nullInt(next.LeaseVersion), nullText(next.LeaseState), next.GPUUUIDs,
		next.LeaseGrantedAt, next.BoundAt, nullText(next.PodUID), nullText(next.ContainerID), nullText(next.BootID), next.CommandSeq, next.EnhancerRevision, next.SeatGeneration, next.IdleTimeoutSec, next.LastActivityAt,
		nullText(next.SealingReason), next.SealingStartedAt, nullText(next.FailureReason), cleanup, control)
	if err != nil {
		return err
	}
	if stageTerminal(next.State) {
		_, err = tx.Exec(ctx, `UPDATE studio.world_stage_runtime_slots SET holder_organization_id=NULL,holder_project_id=NULL,holder_session_id=NULL,generation=generation+1,updated_at=now() WHERE slot_id=$1 AND holder_session_id=$2`, next.RuntimeSlot, next.SessionID)
	}
	return err
}

func (p *PostgresStageStore) OpenSession(ctx context.Context, s StageSession) (StageSession, bool, error) {
	var out StageSession
	replayed := false
	err := p.inTx(ctx, func(tx pgx.Tx) error {
		// Serialize placement before taking the chosen slot lock, including across replicas.
		if s.dual {
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(74211058)`); err != nil {
				return err
			}
			var busy bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM studio.world_stage_sessions WHERE runtime_slot=$1 AND state NOT IN ('closed','failed'))`, s.RuntimeSlot).Scan(&busy); err != nil {
				return err
			}
			if busy {
				s.RuntimeSlot = secondSlot
			}
		}
		// 1. runtime slot reservation
		if _, err := tx.Exec(ctx, `INSERT INTO studio.world_stage_runtime_slots(slot_id) VALUES($1) ON CONFLICT (slot_id) DO NOTHING`, s.RuntimeSlot); err != nil {
			return err
		}
		var holder *string
		if err := tx.QueryRow(ctx, `SELECT holder_session_id FROM studio.world_stage_runtime_slots WHERE slot_id=$1 FOR UPDATE`, s.RuntimeSlot).Scan(&holder); err != nil {
			return err
		}
		// 2. organization/project idempotency record
		ex, err := scanStageSession(tx.QueryRow(ctx, `SELECT `+stageSessionColumns+` FROM studio.world_stage_sessions WHERE organization_id=$1 AND project_id=$2 AND idempotency_key=$3 FOR UPDATE`, s.OrganizationID, s.ProjectID, s.IdempotencyKey))
		if err == nil {
			if ex.InputDigest != s.InputDigest {
				return errStageIdemConflict
			}
			out, replayed = ex, true
			return nil
		}
		if !errors.Is(err, errStageNotFound) {
			return err
		}
		if s.dual {
			existing, e := scanStageSession(tx.QueryRow(ctx, `SELECT `+stageSessionColumns+` FROM studio.world_stage_sessions WHERE organization_id=$1 AND project_id=$2 AND set_revision_id=$3 AND state NOT IN ('closed','failed') FOR UPDATE`, s.OrganizationID, s.ProjectID, s.SetRevisionID))
			if e == nil {
				out, replayed = existing, true
				return nil
			}
			if !errors.Is(e, errStageNotFound) {
				return e
			}
		}
		if holder != nil {
			var active bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM studio.world_stage_sessions WHERE session_id=$1 AND state NOT IN ('closed','failed'))`, *holder).Scan(&active); err != nil {
				return err
			}
			if active {
				return errStageRuntimeBusy
			}
		}
		if s.State != StageQueued || s.ResourcesAllocated || s.NeverAllocated || len(s.CleanupReceipt) > 0 {
			return fmt.Errorf("%w: session must start queued", errStageInvalidStorage)
		}
		control, err := json.Marshal(s.Control)
		if err != nil {
			return err
		}
		// 3. session row
		row := tx.QueryRow(ctx, `INSERT INTO studio.world_stage_sessions(organization_id,project_id,session_id,set_revision_id,idempotency_key,input_digest,requested_by,runtime_slot,state,generation,run_nonce,
enhancer_revision,seat_generation,idle_timeout_sec,last_activity_at,control) VALUES($1,$2,$3,$4,$5,$6,$7,$8,'queued',$9,$10,$11,$12,$13,$14,$15) RETURNING `+stageSessionColumns,
			s.OrganizationID, s.ProjectID, s.SessionID, s.SetRevisionID, s.IdempotencyKey, s.InputDigest, s.RequestedBy, s.RuntimeSlot, s.Generation, s.RunNonce,
			s.EnhancerRevision, s.SeatGeneration, s.IdleTimeoutSec, s.LastActivityAt, control)
		if out, err = scanStageSession(row); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE studio.world_stage_runtime_slots SET holder_organization_id=$2,holder_project_id=$3,holder_session_id=$4,generation=generation+1,updated_at=now() WHERE slot_id=$1`, s.RuntimeSlot, s.OrganizationID, s.ProjectID, s.SessionID)
		return err
	})
	return out, replayed, err
}

func (p *PostgresStageStore) GetSession(ctx context.Context, orgID, projectID, sessionID string) (StageSession, error) {
	return scanStageSession(p.db.QueryRow(ctx, `SELECT `+stageSessionColumns+` FROM studio.world_stage_sessions WHERE organization_id=$1 AND project_id=$2 AND session_id=$3`, orgID, projectID, sessionID))
}

func (p *PostgresStageStore) LoadSession(ctx context.Context, sessionID string) (StageSession, error) {
	return scanStageSession(p.db.QueryRow(ctx, `SELECT `+stageSessionColumns+` FROM studio.world_stage_sessions WHERE session_id=$1`, sessionID))
}

// Do not mutate terminal records. A later attempt supersedes a failed one.
func (p *PostgresStageStore) ListStageFailures(ctx context.Context, org string) ([]StageSession, error) {
	rows, err := p.db.Query(ctx, `SELECT `+stageSessionColumns+` FROM studio.world_stage_sessions s
 WHERE organization_id=$1 AND state='failed' AND NOT EXISTS (
 SELECT 1 FROM studio.world_stage_sessions newer
 WHERE newer.organization_id=s.organization_id AND newer.project_id=s.project_id
 AND newer.set_revision_id=s.set_revision_id AND (newer.created_at,newer.session_id)>(s.created_at,s.session_id))
 ORDER BY created_at DESC LIMIT 20`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []StageSession
	for rows.Next() {
		s, e := scanStageSession(rows)
		if e != nil {
			return nil, e
		}
		result = append(result, s)
	}
	return result, rows.Err()
}

func (p *PostgresStageStore) ListActiveSessions(ctx context.Context) ([]StageSession, error) {
	rows, err := p.db.Query(ctx, `SELECT `+stageSessionColumns+` FROM studio.world_stage_sessions WHERE state NOT IN ('closed','failed') ORDER BY session_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StageSession{}
	for rows.Next() {
		s, err := scanStageSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (p *PostgresStageStore) MutateSession(ctx context.Context, orgID, projectID, sessionID string, fn func(*StageSession) error) (StageSession, error) {
	var out StageSession
	var fnErr error
	err := p.inTx(ctx, func(tx pgx.Tx) error {
		old, err := lockSlotThenSession(ctx, tx, orgID, projectID, sessionID)
		if err != nil {
			return err
		}
		next := old.clone()
		if fnErr = fn(&next); fnErr != nil {
			out = old
			return fnErr
		}
		if sessionUnchanged(old, next) {
			out = old
			return nil
		}
		if err := writeStageSession(ctx, tx, old, next); err != nil {
			return err
		}
		out = next
		return nil
	})
	if fnErr != nil {
		return out, fnErr
	}
	if err != nil {
		return StageSession{}, err
	}
	return p.GetSession(ctx, orgID, projectID, sessionID)
}

const stageCommandColumns = `organization_id,project_id,session_id,command_seq,generation,kind,idempotency_key,request_digest,payload,status,applied_frame_id,applied_payload,history_reset,created_at,applied_at`

func scanStageCommand(row pgx.Row) (StageCommand, error) {
	var c StageCommand
	var key *string
	var payload, applied []byte
	err := row.Scan(&c.OrganizationID, &c.ProjectID, &c.SessionID, &c.CommandSeq, &c.Generation, &c.Kind, &key, &c.RequestDigest, &payload, &c.Status, &c.AppliedFrameID, &applied, &c.HistoryReset, &c.CreatedAt, &c.AppliedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return StageCommand{}, errStageNotFound
	}
	if err != nil {
		return StageCommand{}, err
	}
	c.IdempotencyKey = derefText(key)
	c.Payload = json.RawMessage(payload)
	if len(applied) > 0 {
		c.AppliedPayload = json.RawMessage(applied)
	}
	return c, nil
}

func (p *PostgresStageStore) AppendCommand(ctx context.Context, orgID, projectID, sessionID string, cmd StageCommand, fn func(*StageSession, *StageCommand) error) (StageSession, StageCommand, bool, error) {
	var outS StageSession
	var outC StageCommand
	replayed := false
	var fnErr error
	err := p.inTx(ctx, func(tx pgx.Tx) error {
		old, err := lockSlotThenSession(ctx, tx, orgID, projectID, sessionID)
		if err != nil {
			return err
		}
		if cmd.IdempotencyKey != "" {
			ex, err := scanStageCommand(tx.QueryRow(ctx, `SELECT `+stageCommandColumns+` FROM studio.world_stage_commands WHERE organization_id=$1 AND project_id=$2 AND session_id=$3 AND kind=$4 AND idempotency_key=$5`, orgID, projectID, sessionID, cmd.Kind, cmd.IdempotencyKey))
			if err == nil {
				if ex.RequestDigest != cmd.RequestDigest {
					return errStageIdemConflict
				}
				outS, outC, replayed = old, ex, true
				return nil
			}
			if !errors.Is(err, errStageNotFound) {
				return err
			}
		}
		next := old.clone()
		cmd.OrganizationID, cmd.ProjectID, cmd.SessionID = orgID, projectID, sessionID
		cmd.CommandSeq = next.CommandSeq + 1
		cmd.Generation = next.Generation
		if cmd.Status == "" {
			cmd.Status = "pending"
		}
		if fnErr = fn(&next, &cmd); fnErr != nil {
			outS = old
			return fnErr
		}
		next.CommandSeq = cmd.CommandSeq
		if err := writeStageSession(ctx, tx, old, next); err != nil {
			return err
		}
		var applied any
		if len(cmd.AppliedPayload) > 0 {
			applied = []byte(cmd.AppliedPayload)
		}
		row := tx.QueryRow(ctx, `INSERT INTO studio.world_stage_commands(organization_id,project_id,session_id,command_seq,generation,kind,idempotency_key,request_digest,payload,status,applied_frame_id,applied_payload,history_reset,applied_at)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14) RETURNING `+stageCommandColumns,
			orgID, projectID, sessionID, cmd.CommandSeq, cmd.Generation, cmd.Kind, nullText(cmd.IdempotencyKey), cmd.RequestDigest, []byte(cmd.Payload), cmd.Status, cmd.AppliedFrameID, applied, cmd.HistoryReset, cmd.AppliedAt)
		if outC, err = scanStageCommand(row); err != nil {
			return err
		}
		outS = next
		return nil
	})
	if fnErr != nil {
		return outS, StageCommand{}, false, fnErr
	}
	if err != nil {
		return StageSession{}, StageCommand{}, false, err
	}
	return outS, outC, replayed, nil
}

func (p *PostgresStageStore) SettleCommand(ctx context.Context, orgID, projectID, sessionID string, seq int64, fn func(*StageSession, *StageCommand) error) (StageSession, StageCommand, error) {
	var outS StageSession
	var outC StageCommand
	var fnErr error
	err := p.inTx(ctx, func(tx pgx.Tx) error {
		old, err := lockSlotThenSession(ctx, tx, orgID, projectID, sessionID)
		if err != nil {
			return err
		}
		oldCmd, err := scanStageCommand(tx.QueryRow(ctx, `SELECT `+stageCommandColumns+` FROM studio.world_stage_commands WHERE organization_id=$1 AND project_id=$2 AND session_id=$3 AND command_seq=$4 FOR UPDATE`, orgID, projectID, sessionID, seq))
		if err != nil {
			return err
		}
		next := old.clone()
		nextCmd := oldCmd.clone()
		if fnErr = fn(&next, &nextCmd); fnErr != nil {
			outS, outC = old, oldCmd
			return fnErr
		}
		if err := validateCommandSettle(oldCmd, nextCmd); err != nil {
			return err
		}
		if !stageTerminal(old.State) {
			if err := writeStageSession(ctx, tx, old, next); err != nil {
				return err
			}
		}
		var applied any
		if len(nextCmd.AppliedPayload) > 0 {
			applied = []byte(nextCmd.AppliedPayload)
		}
		if nextCmd.Status != oldCmd.Status {
			if _, err := tx.Exec(ctx, `UPDATE studio.world_stage_commands SET status=$5,applied_frame_id=$6,applied_payload=$7,history_reset=$8,applied_at=$9 WHERE organization_id=$1 AND project_id=$2 AND session_id=$3 AND command_seq=$4`,
				orgID, projectID, sessionID, seq, nextCmd.Status, nextCmd.AppliedFrameID, applied, nextCmd.HistoryReset, nextCmd.AppliedAt); err != nil {
				return err
			}
		}
		outS, outC = next, nextCmd
		return nil
	})
	if fnErr != nil {
		return outS, outC, fnErr
	}
	return outS, outC, err
}

func (p *PostgresStageStore) ListCommands(ctx context.Context, orgID, projectID, sessionID string) ([]StageCommand, error) {
	rows, err := p.db.Query(ctx, `SELECT `+stageCommandColumns+` FROM studio.world_stage_commands WHERE organization_id=$1 AND project_id=$2 AND session_id=$3 ORDER BY command_seq`, orgID, projectID, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StageCommand{}
	for rows.Next() {
		c, err := scanStageCommand(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

const stageTakeColumns = `organization_id,project_id,session_id,take_id,idempotency_key,request_digest,name,state,start_frame,end_frame,look_reproducibility,write_id,payload,sha256,size_bytes,
artifact_store_id,artifact_id,artifact_version_id,failure_reason,created_at,sealed_at`

func scanStageTake(row pgx.Row) (StageTake, error) {
	var t StageTake
	var store, art, ver, fail *string
	var payload []byte
	err := row.Scan(&t.OrganizationID, &t.ProjectID, &t.SessionID, &t.TakeID, &t.IdempotencyKey, &t.RequestDigest, &t.Name, &t.State, &t.StartFrame, &t.EndFrame, &t.LookReproducibility, &t.WriteID, &payload, &t.SHA256, &t.SizeBytes,
		&store, &art, &ver, &fail, &t.CreatedAt, &t.SealedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return StageTake{}, errStageNotFound
	}
	if err != nil {
		return StageTake{}, err
	}
	t.Payload = json.RawMessage(payload)
	t.ArtifactStoreID, t.ArtifactID, t.ArtifactVersionID, t.FailureReason = derefText(store), derefText(art), derefText(ver), derefText(fail)
	return t, nil
}

func (p *PostgresStageStore) ReserveTake(ctx context.Context, take StageTake, fn func(*StageSession) error) (StageTake, bool, error) {
	var out StageTake
	replayed := false
	var fnErr error
	err := p.inTx(ctx, func(tx pgx.Tx) error {
		old, err := lockSlotThenSession(ctx, tx, take.OrganizationID, take.ProjectID, take.SessionID)
		if err != nil {
			return err
		}
		ex, err := scanStageTake(tx.QueryRow(ctx, `SELECT `+stageTakeColumns+` FROM studio.world_stage_takes WHERE organization_id=$1 AND project_id=$2 AND session_id=$3 AND idempotency_key=$4 FOR UPDATE`, take.OrganizationID, take.ProjectID, take.SessionID, take.IdempotencyKey))
		if err == nil {
			if ex.RequestDigest != take.RequestDigest {
				return errStageIdemConflict
			}
			out, replayed = ex, true
			return nil
		}
		if !errors.Is(err, errStageNotFound) {
			return err
		}
		if fn != nil {
			next := old.clone()
			if fnErr = fn(&next); fnErr != nil {
				return fnErr
			}
			if !stageTerminal(old.State) {
				if err := writeStageSession(ctx, tx, old, next); err != nil {
					return err
				}
			}
		}
		row := tx.QueryRow(ctx, `INSERT INTO studio.world_stage_takes(organization_id,project_id,session_id,take_id,idempotency_key,request_digest,name,state,start_frame,end_frame,look_reproducibility,write_id,payload,sha256,size_bytes)
VALUES($1,$2,$3,$4,$5,$6,$7,'sealing',$8,$9,$10,$11,$12,$13,$14) RETURNING `+stageTakeColumns,
			take.OrganizationID, take.ProjectID, take.SessionID, take.TakeID, take.IdempotencyKey, take.RequestDigest, take.Name, take.StartFrame, take.EndFrame, take.LookReproducibility, take.WriteID, []byte(take.Payload), take.SHA256, take.SizeBytes)
		out, err = scanStageTake(row)
		return err
	})
	if fnErr != nil {
		return StageTake{}, false, fnErr
	}
	return out, replayed, err
}

func (p *PostgresStageStore) UpdateTake(ctx context.Context, orgID, projectID, takeID string, fn func(*StageTake) error) (StageTake, error) {
	var out StageTake
	var fnErr error
	err := p.inTx(ctx, func(tx pgx.Tx) error {
		var sessionID string
		if err := tx.QueryRow(ctx, `SELECT session_id FROM studio.world_stage_takes WHERE organization_id=$1 AND project_id=$2 AND take_id=$3`, orgID, projectID, takeID).Scan(&sessionID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errStageNotFound
			}
			return err
		}
		if _, err := lockSlotThenSession(ctx, tx, orgID, projectID, sessionID); err != nil {
			return err
		}
		old, err := scanStageTake(tx.QueryRow(ctx, `SELECT `+stageTakeColumns+` FROM studio.world_stage_takes WHERE organization_id=$1 AND project_id=$2 AND take_id=$3 FOR UPDATE`, orgID, projectID, takeID))
		if err != nil {
			return err
		}
		next := old.clone()
		if fnErr = fn(&next); fnErr != nil {
			out = old
			return fnErr
		}
		if err := validateTakeUpdate(old, next); err != nil {
			return err
		}
		row := tx.QueryRow(ctx, `UPDATE studio.world_stage_takes SET state=$4,artifact_store_id=$5,artifact_id=$6,artifact_version_id=$7,failure_reason=$8,sealed_at=$9 WHERE organization_id=$1 AND project_id=$2 AND take_id=$3 RETURNING `+stageTakeColumns,
			orgID, projectID, takeID, next.State, nullText(next.ArtifactStoreID), nullText(next.ArtifactID), nullText(next.ArtifactVersionID), nullText(next.FailureReason), next.SealedAt)
		out, err = scanStageTake(row)
		return err
	})
	if fnErr != nil {
		return out, fnErr
	}
	return out, err
}

func (p *PostgresStageStore) GetTake(ctx context.Context, orgID, projectID, takeID string) (StageTake, error) {
	return scanStageTake(p.db.QueryRow(ctx, `SELECT `+stageTakeColumns+` FROM studio.world_stage_takes WHERE organization_id=$1 AND project_id=$2 AND take_id=$3`, orgID, projectID, takeID))
}

func (p *PostgresStageStore) GetTakeByKey(ctx context.Context, orgID, projectID, sessionID, key string) (StageTake, error) {
	return scanStageTake(p.db.QueryRow(ctx, `SELECT `+stageTakeColumns+` FROM studio.world_stage_takes WHERE organization_id=$1 AND project_id=$2 AND session_id=$3 AND idempotency_key=$4`, orgID, projectID, sessionID, key))
}

var _ StageStore = (*PostgresStageStore)(nil)
var _ StageStore = (*MemoryStageStore)(nil)

func stageNow(now func() time.Time) time.Time {
	if now == nil {
		return time.Now().UTC()
	}
	return now().UTC()
}
