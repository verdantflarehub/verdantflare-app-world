package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// L2 replay job states (studio.world_stage_replays, migration 0031).
const (
	ReplayQueued     = "queued"
	ReplayLeasing    = "leasing"
	ReplayRendering  = "rendering"
	ReplayEnhancing  = "enhancing"
	ReplayPublishing = "publishing"
	ReplayDone       = "done"
	ReplayFailed     = "failed"
)

// StageReplay is one persisted L2 replay job.
type StageReplay struct {
	OrganizationID      string          `json:"organization_id"`
	ProjectID           string          `json:"project_id"`
	ReplayJobID         string          `json:"replay_job_id"`
	TakeID              string          `json:"take_id"`
	IdempotencyKey      string          `json:"idempotency_key"`
	RequestDigest       string          `json:"request_digest"`
	LookReproducibility string          `json:"look_reproducibility"`
	QualityProfile      string          `json:"quality_profile"`
	Plan                json.RawMessage `json:"plan"`
	State               string          `json:"state"`
	RuntimeSlot         string          `json:"runtime_slot"`
	LeaseID             string          `json:"lease_id,omitempty"`
	FencingToken        int64           `json:"fencing_token,omitempty"`
	PodUID              string          `json:"pod_uid,omitempty"`
	ContainerID         string          `json:"container_id,omitempty"`
	BootID              string          `json:"boot_id,omitempty"`
	Progress            json.RawMessage `json:"progress"`
	Receipt             json.RawMessage `json:"receipt,omitempty"`
	Outputs             json.RawMessage `json:"outputs,omitempty"`
	FailureReason       string          `json:"failure_reason,omitempty"`
	CreatedAt           time.Time       `json:"created_at"`
	UpdatedAt           time.Time       `json:"updated_at"`
	FinishedAt          *time.Time      `json:"finished_at,omitempty"`
}

func (r StageReplay) clone() StageReplay {
	out := r
	out.Plan = append(json.RawMessage(nil), r.Plan...)
	out.Progress = append(json.RawMessage(nil), r.Progress...)
	out.Receipt = append(json.RawMessage(nil), r.Receipt...)
	out.Outputs = append(json.RawMessage(nil), r.Outputs...)
	if r.FinishedAt != nil {
		t := *r.FinishedAt
		out.FinishedAt = &t
	}
	return out
}

func replayTerminal(state string) bool { return state == ReplayDone || state == ReplayFailed }

// replayTransitions mirrors the 0031 row guard so the memory store and tests
// enforce exactly what PostgreSQL enforces.
var replayTransitions = map[string][]string{
	ReplayQueued:     {ReplayLeasing, ReplayFailed},
	ReplayLeasing:    {ReplayQueued, ReplayRendering, ReplayFailed},
	ReplayRendering:  {ReplayEnhancing, ReplayPublishing, ReplayFailed},
	ReplayEnhancing:  {ReplayPublishing, ReplayFailed},
	ReplayPublishing: {ReplayDone, ReplayFailed},
}

func validateReplayUpdate(old, next StageReplay) error {
	if replayTerminal(old.State) {
		return fmt.Errorf("%w: finished stage replay is immutable", errStageInvalidStorage)
	}
	if old.OrganizationID != next.OrganizationID || old.ProjectID != next.ProjectID || old.ReplayJobID != next.ReplayJobID || old.TakeID != next.TakeID ||
		old.IdempotencyKey != next.IdempotencyKey || old.RequestDigest != next.RequestDigest || old.LookReproducibility != next.LookReproducibility ||
		old.QualityProfile != next.QualityProfile || string(old.Plan) != string(next.Plan) || old.RuntimeSlot != next.RuntimeSlot {
		return fmt.Errorf("%w: stage replay request is immutable", errStageInvalidStorage)
	}
	for _, p := range [][2]string{{old.PodUID, next.PodUID}, {old.ContainerID, next.ContainerID}, {old.BootID, next.BootID}} {
		if p[0] != "" && p[0] != p[1] {
			return fmt.Errorf("%w: stage replay target is write-once", errStageInvalidStorage)
		}
	}
	if old.State != next.State {
		ok := false
		for _, s := range replayTransitions[old.State] {
			ok = ok || s == next.State
		}
		if !ok {
			return fmt.Errorf("%w: invalid stage replay transition %s -> %s", errStageInvalidStorage, old.State, next.State)
		}
	}
	if next.State == ReplayEnhancing && next.LookReproducibility != LookCyclesPlusDLSS5 {
		return fmt.Errorf("%w: raw replay never runs the enhancer", errStageInvalidStorage)
	}
	if next.State == ReplayDone && (len(next.Outputs) == 0 || len(next.Receipt) == 0) {
		return fmt.Errorf("%w: done replay needs outputs and receipt", errStageInvalidStorage)
	}
	if next.State == ReplayFailed && next.FailureReason == "" {
		return fmt.Errorf("%w: failed replay needs a reason", errStageInvalidStorage)
	}
	return nil
}

// StageReplayStore persists L2 replay jobs.
type StageReplayStore interface {
	// CreateReplay inserts a queued job, or returns the existing job for the same
	// (org, project, idempotency_key) with created=false.
	CreateReplay(ctx context.Context, r StageReplay) (StageReplay, bool, error)
	GetReplay(ctx context.Context, orgID, projectID, replayJobID string) (StageReplay, error)
	// ListActiveReplays is used by the scheduler, which is not tenant scoped.
	ListActiveReplays(ctx context.Context) ([]StageReplay, error)
	UpdateReplay(ctx context.Context, orgID, projectID, replayJobID string, fn func(*StageReplay) error) (StageReplay, error)
}

// ---- memory ----

type memoryReplays struct {
	mu   sync.Mutex
	jobs map[string]StageReplay
}

func (m *MemoryStageStore) replays() *memoryReplays {
	m.replayOnce.Do(func() { m.replayStore = &memoryReplays{jobs: map[string]StageReplay{}} })
	return m.replayStore
}

func (m *MemoryStageStore) CreateReplay(_ context.Context, r StageReplay) (StageReplay, bool, error) {
	m.mu.Lock()
	take, ok := m.takes[r.TakeID]
	m.mu.Unlock()
	if !ok || take.OrganizationID != r.OrganizationID || take.ProjectID != r.ProjectID || take.State != "sealed" || take.LookReproducibility != r.LookReproducibility {
		return StageReplay{}, false, fmt.Errorf("%w: stage replay needs a sealed take with the same look", errStageInvalidStorage)
	}
	rs := m.replays()
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for _, ex := range rs.jobs {
		if ex.OrganizationID == r.OrganizationID && ex.ProjectID == r.ProjectID && ex.IdempotencyKey == r.IdempotencyKey {
			if ex.RequestDigest != r.RequestDigest {
				return StageReplay{}, false, errStageIdemConflict
			}
			return ex.clone(), false, nil
		}
	}
	if _, dup := rs.jobs[r.ReplayJobID]; dup {
		return StageReplay{}, false, errStageIdemConflict
	}
	now := stageNow(m.now)
	r.State, r.CreatedAt, r.UpdatedAt = ReplayQueued, now, now
	if len(r.Progress) == 0 {
		r.Progress = json.RawMessage(`{}`)
	}
	rs.jobs[r.ReplayJobID] = r.clone()
	return r.clone(), true, nil
}

func (m *MemoryStageStore) GetReplay(_ context.Context, orgID, projectID, id string) (StageReplay, error) {
	rs := m.replays()
	rs.mu.Lock()
	defer rs.mu.Unlock()
	r, ok := rs.jobs[id]
	if !ok || r.OrganizationID != orgID || r.ProjectID != projectID {
		return StageReplay{}, errStageNotFound
	}
	return r.clone(), nil
}

func (m *MemoryStageStore) ListActiveReplays(_ context.Context) ([]StageReplay, error) {
	rs := m.replays()
	rs.mu.Lock()
	defer rs.mu.Unlock()
	var out []StageReplay
	for _, r := range rs.jobs {
		if !replayTerminal(r.State) {
			out = append(out, r.clone())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (m *MemoryStageStore) UpdateReplay(_ context.Context, orgID, projectID, id string, fn func(*StageReplay) error) (StageReplay, error) {
	rs := m.replays()
	rs.mu.Lock()
	defer rs.mu.Unlock()
	old, ok := rs.jobs[id]
	if !ok || old.OrganizationID != orgID || old.ProjectID != projectID {
		return StageReplay{}, errStageNotFound
	}
	next := old.clone()
	if err := fn(&next); err != nil {
		return old.clone(), err
	}
	if err := validateReplayUpdate(old, next); err != nil {
		return StageReplay{}, err
	}
	next.UpdatedAt = stageNow(m.now)
	if replayTerminal(next.State) && next.FinishedAt == nil {
		t := next.UpdatedAt
		next.FinishedAt = &t
	}
	rs.jobs[id] = next.clone()
	return next.clone(), nil
}

// ---- postgres ----

const stageReplayColumns = `organization_id,project_id,replay_job_id,take_id,idempotency_key,request_digest,look_reproducibility,quality_profile,plan,state,runtime_slot,
lease_id,fencing_token,pod_uid,container_id,boot_id,progress,receipt,outputs,failure_reason,created_at,updated_at,finished_at`

func scanStageReplay(row pgx.Row) (StageReplay, error) {
	var r StageReplay
	var plan, progress, receipt, outputs []byte
	var lease, pod, cid, boot, fail *string
	var fence *int64
	err := row.Scan(&r.OrganizationID, &r.ProjectID, &r.ReplayJobID, &r.TakeID, &r.IdempotencyKey, &r.RequestDigest, &r.LookReproducibility, &r.QualityProfile, &plan, &r.State, &r.RuntimeSlot,
		&lease, &fence, &pod, &cid, &boot, &progress, &receipt, &outputs, &fail, &r.CreatedAt, &r.UpdatedAt, &r.FinishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return StageReplay{}, errStageNotFound
	}
	if err != nil {
		return StageReplay{}, err
	}
	r.Plan, r.Progress, r.Receipt, r.Outputs = plan, progress, receipt, outputs
	r.LeaseID, r.PodUID, r.ContainerID, r.BootID, r.FailureReason = derefText(lease), derefText(pod), derefText(cid), derefText(boot), derefText(fail)
	if fence != nil {
		r.FencingToken = *fence
	}
	return r, nil
}

func nullJSON(b json.RawMessage) []byte {
	if len(b) == 0 {
		return nil
	}
	return []byte(b)
}

func (p *PostgresStageStore) CreateReplay(ctx context.Context, r StageReplay) (StageReplay, bool, error) {
	var out StageReplay
	created := false
	err := p.inTx(ctx, func(tx pgx.Tx) error {
		ex, err := scanStageReplay(tx.QueryRow(ctx, `SELECT `+stageReplayColumns+` FROM studio.world_stage_replays WHERE organization_id=$1 AND project_id=$2 AND idempotency_key=$3 FOR UPDATE`,
			r.OrganizationID, r.ProjectID, r.IdempotencyKey))
		if err == nil {
			if ex.RequestDigest != r.RequestDigest {
				return errStageIdemConflict
			}
			out = ex
			return nil
		}
		if !errors.Is(err, errStageNotFound) {
			return err
		}
		out, err = scanStageReplay(tx.QueryRow(ctx, `INSERT INTO studio.world_stage_replays(organization_id,project_id,replay_job_id,take_id,idempotency_key,request_digest,look_reproducibility,quality_profile,plan,runtime_slot)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) RETURNING `+stageReplayColumns,
			r.OrganizationID, r.ProjectID, r.ReplayJobID, r.TakeID, r.IdempotencyKey, r.RequestDigest, r.LookReproducibility, r.QualityProfile, []byte(r.Plan), r.RuntimeSlot))
		created = err == nil
		return err
	})
	return out, created, err
}

func (p *PostgresStageStore) GetReplay(ctx context.Context, orgID, projectID, id string) (StageReplay, error) {
	return scanStageReplay(p.db.QueryRow(ctx, `SELECT `+stageReplayColumns+` FROM studio.world_stage_replays WHERE organization_id=$1 AND project_id=$2 AND replay_job_id=$3`, orgID, projectID, id))
}

func (p *PostgresStageStore) ListActiveReplays(ctx context.Context) ([]StageReplay, error) {
	rows, err := p.db.Query(ctx, `SELECT `+stageReplayColumns+` FROM studio.world_stage_replays WHERE state NOT IN ('done','failed') ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StageReplay
	for rows.Next() {
		r, err := scanStageReplay(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (p *PostgresStageStore) UpdateReplay(ctx context.Context, orgID, projectID, id string, fn func(*StageReplay) error) (StageReplay, error) {
	var out StageReplay
	var fnErr error
	err := p.inTx(ctx, func(tx pgx.Tx) error {
		old, err := scanStageReplay(tx.QueryRow(ctx, `SELECT `+stageReplayColumns+` FROM studio.world_stage_replays WHERE organization_id=$1 AND project_id=$2 AND replay_job_id=$3 FOR UPDATE`, orgID, projectID, id))
		if err != nil {
			return err
		}
		next := old.clone()
		if fnErr = fn(&next); fnErr != nil {
			out = old
			return fnErr
		}
		if err := validateReplayUpdate(old, next); err != nil {
			return err
		}
		var fence *int64
		if next.FencingToken != 0 {
			fence = &next.FencingToken
		}
		finished := next.FinishedAt
		if replayTerminal(next.State) && finished == nil {
			t := time.Now().UTC()
			finished = &t
		}
		out, err = scanStageReplay(tx.QueryRow(ctx, `UPDATE studio.world_stage_replays SET state=$4,lease_id=$5,fencing_token=$6,pod_uid=$7,container_id=$8,boot_id=$9,progress=$10,receipt=$11,outputs=$12,failure_reason=$13,updated_at=now(),finished_at=$14
WHERE organization_id=$1 AND project_id=$2 AND replay_job_id=$3 RETURNING `+stageReplayColumns,
			orgID, projectID, id, next.State, nullText(next.LeaseID), fence, nullText(next.PodUID), nullText(next.ContainerID), nullText(next.BootID),
			[]byte(next.Progress), nullJSON(next.Receipt), nullJSON(next.Outputs), nullText(next.FailureReason), finished))
		return err
	})
	if fnErr != nil {
		return out, fnErr
	}
	return out, err
}

var _ StageReplayStore = (*PostgresStageStore)(nil)
var _ StageReplayStore = (*MemoryStageStore)(nil)
