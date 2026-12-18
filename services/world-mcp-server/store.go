package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const migrationSQL = `
CREATE SCHEMA IF NOT EXISTS world_mcp;
CREATE TABLE IF NOT EXISTS world_mcp.reconstruct_jobs (
    job_id text PRIMARY KEY,
    organization_id text NOT NULL,
    authority_user_id text NOT NULL,
    project_id text NOT NULL,
    route text NOT NULL CHECK (route IN ('route_a','route_b','route_c','route_d')),
    input_file_ids text[] NOT NULL CHECK (cardinality(input_file_ids) > 0),
    prior_revision_id text NOT NULL,
    idempotency_key text NOT NULL,
    input_digest text NOT NULL,
    write_id text NOT NULL,
    state text NOT NULL DEFAULT 'queued',
    stage text NOT NULL DEFAULT 'queued',
    attempt integer NOT NULL DEFAULT 0 CHECK (attempt >= 0),
    lease_id text,
    generation bigint NOT NULL DEFAULT 0 CHECK (generation >= 0),
    result_json jsonb,
    published_revision_id text,
    publish_key text,
    publish_expected text,
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE(organization_id, project_id, idempotency_key),
    UNIQUE(organization_id, project_id, publish_key),
    CHECK (state IN ('queued','acquiring','running','validating','succeeded','failed','cancelling','cancelled')),
    CHECK ((state = 'succeeded') = (result_json IS NOT NULL)),
    CHECK (published_revision_id IS NULL OR state = 'succeeded')
);
DO $$
DECLARE
    con_name text;
BEGIN
    FOR con_name IN
        SELECT c.conname
        FROM pg_constraint c
        JOIN pg_class t ON t.oid = c.conrelid
        JOIN pg_namespace n ON n.oid = t.relnamespace
        WHERE n.nspname = 'world_mcp'
          AND t.relname = 'reconstruct_jobs'
          AND c.contype = 'c'
          AND pg_get_constraintdef(c.oid) ILIKE '%route%'
          AND pg_get_constraintdef(c.oid) NOT ILIKE '%route_d%'
    LOOP
        EXECUTE format('ALTER TABLE world_mcp.reconstruct_jobs DROP CONSTRAINT %I', con_name);
    END LOOP;
    IF NOT EXISTS (
        SELECT 1
        FROM pg_constraint c
        JOIN pg_class t ON t.oid = c.conrelid
        JOIN pg_namespace n ON n.oid = t.relnamespace
        WHERE n.nspname = 'world_mcp'
          AND t.relname = 'reconstruct_jobs'
          AND c.contype = 'c'
          AND pg_get_constraintdef(c.oid) ILIKE '%route_d%'
    ) THEN
        ALTER TABLE world_mcp.reconstruct_jobs
            ADD CONSTRAINT world_mcp_reconstruct_jobs_route_check
            CHECK (route IN ('route_a','route_b','route_c','route_d'));
    END IF;
END $$;
`

type JobRecord struct {
	JobID               string          `json:"job_id"`
	OrganizationID      string          `json:"organization_id"`
	AuthorityUserID     string          `json:"authority_user_id"`
	ProjectID           string          `json:"project_id"`
	Route               string          `json:"route"`
	InputFileIDs        []string        `json:"input_file_ids"`
	PriorRevisionID     string          `json:"prior_revision_id"`
	IdempotencyKey      string          `json:"idempotency_key"`
	InputDigest         string          `json:"input_digest"`
	WriteID             string          `json:"write_id"`
	State               string          `json:"state"`
	Stage               string          `json:"stage"`
	Attempt             int             `json:"attempt"`
	LeaseID             string          `json:"lease_id,omitempty"`
	ResultJSON          json.RawMessage `json:"result_json,omitempty"`
	PublishedRevisionID string          `json:"published_revision_id,omitempty"`
	PublishKey          string          `json:"publish_key,omitempty"`
	PublishExpected     string          `json:"publish_expected,omitempty"`
	UpdatedAt           time.Time       `json:"updated_at"`
}

func (j JobRecord) OutputDigest() string {
	if len(j.ResultJSON) == 0 {
		return ""
	}
	var canonical any
	if json.Unmarshal(j.ResultJSON, &canonical) != nil {
		s := sha256.Sum256(j.ResultJSON)
		return hex.EncodeToString(s[:])
	}
	raw, _ := json.Marshal(canonical)
	s := sha256.Sum256(raw)
	return hex.EncodeToString(s[:])
}

type MigrationEntry struct {
	JobID               string `json:"job_id"`
	State               string `json:"state"`
	InputDigest         string `json:"input_digest"`
	OutputDigest        string `json:"output_digest"`
	PublishedRevisionID string `json:"published_revision_id,omitempty"`
}

type MigrationManifest struct {
	ExportedAt time.Time        `json:"exported_at"`
	InFlight   int              `json:"in_flight"`
	Count      int              `json:"count"`
	Entries    []MigrationEntry `json:"entries"`
	Records    []JobRecord      `json:"records"`
}

type MigrationDiff struct {
	BeforeCount    int      `json:"before_count"`
	AfterCount     int      `json:"after_count"`
	MissingInAfter []string `json:"missing_in_after"`
	ExtraInAfter   []string `json:"extra_in_after"`
	DuplicateIDs   []string `json:"duplicate_ids"`
	MismatchedIDs  []string `json:"mismatched_ids"`
}

func (d MigrationDiff) Equal() bool {
	return d.BeforeCount == d.AfterCount && len(d.MissingInAfter) == 0 && len(d.ExtraInAfter) == 0 && len(d.DuplicateIDs) == 0 && len(d.MismatchedIDs) == 0
}

func BuildMigrationManifest(records []JobRecord) MigrationManifest {
	sorted := append([]JobRecord(nil), records...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].JobID < sorted[j].JobID })
	entries := make([]MigrationEntry, 0, len(sorted))
	inFlight := 0
	for _, r := range sorted {
		if r.State == "queued" || r.State == "acquiring" || r.State == "running" || r.State == "validating" || r.State == "cancelling" {
			inFlight++
		}
		entries = append(entries, MigrationEntry{
			JobID:               r.JobID,
			State:               r.State,
			InputDigest:         r.InputDigest,
			OutputDigest:        r.OutputDigest(),
			PublishedRevisionID: r.PublishedRevisionID,
		})
	}
	return MigrationManifest{
		ExportedAt: time.Now().UTC(),
		InFlight:   inFlight,
		Count:      len(sorted),
		Entries:    entries,
		Records:    sorted,
	}
}

func CompareMigrationManifests(before, after MigrationManifest) MigrationDiff {
	diff := MigrationDiff{
		BeforeCount: before.Count,
		AfterCount:  after.Count,
	}
	beforeMap := make(map[string]MigrationEntry, len(before.Entries))
	for _, e := range before.Entries {
		if _, dup := beforeMap[e.JobID]; dup {
			diff.DuplicateIDs = append(diff.DuplicateIDs, e.JobID)
		}
		beforeMap[e.JobID] = e
	}
	afterMap := make(map[string]MigrationEntry, len(after.Entries))
	for _, e := range after.Entries {
		if _, dup := afterMap[e.JobID]; dup {
			diff.DuplicateIDs = append(diff.DuplicateIDs, e.JobID)
		}
		afterMap[e.JobID] = e
	}
	for id, b := range beforeMap {
		a, ok := afterMap[id]
		if !ok {
			diff.MissingInAfter = append(diff.MissingInAfter, id)
			continue
		}
		if b.State != a.State || b.InputDigest != a.InputDigest || b.OutputDigest != a.OutputDigest || b.PublishedRevisionID != a.PublishedRevisionID {
			diff.MismatchedIDs = append(diff.MismatchedIDs, id)
		}
	}
	for id := range afterMap {
		if _, ok := beforeMap[id]; !ok {
			diff.ExtraInAfter = append(diff.ExtraInAfter, id)
		}
	}
	sort.Strings(diff.MissingInAfter)
	sort.Strings(diff.ExtraInAfter)
	sort.Strings(diff.DuplicateIDs)
	sort.Strings(diff.MismatchedIDs)
	return diff
}

type JobStore interface {
	CreateOrGet(ctx context.Context, rec JobRecord) (JobRecord, error)
	Get(ctx context.Context, orgID, jobID string) (JobRecord, error)
	List(ctx context.Context, orgID string) ([]JobRecord, error)
	Cancel(ctx context.Context, orgID, jobID string) (JobRecord, error)
	UpdateState(ctx context.Context, jobID, state, stage, leaseID string, result json.RawMessage) error
	ReservePublish(ctx context.Context, orgID, jobID, publishKey, expectedRevision string) (JobRecord, error)
	MarkPublished(ctx context.Context, jobID, revisionID string) (JobRecord, error)
	Delete(ctx context.Context, orgID, jobID string) error
	Cleanup(ctx context.Context, orgID, projectID string, stale, failed, cancelled bool) (int64, error)
	ExportAll(ctx context.Context) ([]JobRecord, error)
	ImportIdempotent(ctx context.Context, records []JobRecord) (imported int, skipped int, err error)
}

type MemoryJobStore struct {
	mu      sync.RWMutex
	byID    map[string]JobRecord
	byIdem  map[string]string
	byPub   map[string]string
}

func NewMemoryJobStore() *MemoryJobStore {
	return &MemoryJobStore{
		byID:   map[string]JobRecord{},
		byIdem: map[string]string{},
		byPub:  map[string]string{},
	}
}

func (m *MemoryJobStore) CreateOrGet(_ context.Context, rec JobRecord) (JobRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	idemKey := rec.OrganizationID + "|" + rec.ProjectID + "|" + rec.IdempotencyKey
	if existingID, ok := m.byIdem[idemKey]; ok {
		existing := m.byID[existingID]
		if existing.InputDigest != rec.InputDigest {
			return JobRecord{}, errConflict
		}
		return existing, nil
	}
	if rec.JobID == "" {
		rec.JobID = uuid.Must(uuid.NewV7()).String()
	}
	if rec.WriteID == "" {
		rec.WriteID = uuid.Must(uuid.NewV7()).String()
	}
	if rec.State == "" {
		rec.State = "queued"
	}
	if rec.Stage == "" {
		rec.Stage = "queued"
	}
	rec.UpdatedAt = time.Now().UTC()
	m.byID[rec.JobID] = rec
	m.byIdem[idemKey] = rec.JobID
	return rec, nil
}

func (m *MemoryJobStore) Get(_ context.Context, orgID, jobID string) (JobRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rec, ok := m.byID[jobID]
	if !ok || rec.OrganizationID != orgID {
		return JobRecord{}, errNotFound
	}
	return rec, nil
}

func (m *MemoryJobStore) List(_ context.Context, orgID string) ([]JobRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]JobRecord, 0)
	for _, r := range m.byID {
		if r.OrganizationID == orgID {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out, nil
}

func (m *MemoryJobStore) Cancel(_ context.Context, orgID, jobID string) (JobRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.byID[jobID]
	if !ok || rec.OrganizationID != orgID {
		return JobRecord{}, errNotFound
	}
	if rec.State == "queued" || rec.State == "acquiring" || rec.State == "running" || rec.State == "validating" {
		rec.State = "cancelling"
		rec.UpdatedAt = time.Now().UTC()
		m.byID[jobID] = rec
	}
	return rec, nil
}

func (m *MemoryJobStore) UpdateState(_ context.Context, jobID, state, stage, leaseID string, result json.RawMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.byID[jobID]
	if !ok {
		return errNotFound
	}
	rec.State = state
	rec.Stage = stage
	if leaseID != "" {
		rec.LeaseID = leaseID
	}
	if len(result) > 0 {
		rec.ResultJSON = append(json.RawMessage(nil), result...)
	}
	rec.UpdatedAt = time.Now().UTC()
	m.byID[jobID] = rec
	return nil
}

func (m *MemoryJobStore) ReservePublish(_ context.Context, orgID, jobID, publishKey, expectedRevision string) (JobRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.byID[jobID]
	if !ok || rec.OrganizationID != orgID {
		return JobRecord{}, errNotFound
	}
	if rec.State != "succeeded" {
		return JobRecord{}, errors.New("JOB_NOT_READY")
	}
	if rec.PublishKey != "" && (rec.PublishKey != publishKey || rec.PublishExpected != expectedRevision) {
		return JobRecord{}, errConflict
	}
	if rec.PublishKey == "" {
		pk := orgID + "|" + rec.ProjectID + "|" + publishKey
		if owner, dup := m.byPub[pk]; dup && owner != jobID {
			return JobRecord{}, errConflict
		}
		m.byPub[pk] = jobID
		rec.PublishKey = publishKey
		rec.PublishExpected = expectedRevision
		rec.UpdatedAt = time.Now().UTC()
		m.byID[jobID] = rec
	}
	return rec, nil
}

func (m *MemoryJobStore) MarkPublished(_ context.Context, jobID, revisionID string) (JobRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.byID[jobID]
	if !ok {
		return JobRecord{}, errNotFound
	}
	if rec.PublishedRevisionID == "" {
		rec.PublishedRevisionID = revisionID
		rec.UpdatedAt = time.Now().UTC()
		m.byID[jobID] = rec
	}
	return rec, nil
}

func (m *MemoryJobStore) Delete(_ context.Context, orgID, jobID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.byID[jobID]
	if !ok || rec.OrganizationID != orgID {
		return errNotFound
	}
	delete(m.byID, jobID)
	delete(m.byIdem, rec.OrganizationID+"|"+rec.ProjectID+"|"+rec.IdempotencyKey)
	return nil
}

func (m *MemoryJobStore) Cleanup(_ context.Context, orgID, projectID string, stale, failed, cancelled bool) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cutoff := time.Now().UTC().Add(-30 * time.Minute)
	var deleted int64
	for id, r := range m.byID {
		if r.OrganizationID != orgID {
			continue
		}
		if projectID != "" && projectID != "all" && r.ProjectID != projectID {
			continue
		}
		isStale := stale && (r.State == "queued" || r.State == "acquiring" || r.State == "running" || r.State == "validating" || r.State == "cancelling") && r.UpdatedAt.Before(cutoff)
		if isStale || (failed && r.State == "failed") || (cancelled && r.State == "cancelled") {
			delete(m.byID, id)
			delete(m.byIdem, r.OrganizationID+"|"+r.ProjectID+"|"+r.IdempotencyKey)
			deleted++
		}
	}
	return deleted, nil
}

func (m *MemoryJobStore) ExportAll(_ context.Context) ([]JobRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]JobRecord, 0, len(m.byID))
	for _, r := range m.byID {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].JobID < out[j].JobID })
	return out, nil
}

func (m *MemoryJobStore) ImportIdempotent(_ context.Context, records []JobRecord) (int, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	imported, skipped := 0, 0
	for _, rec := range records {
		if rec.JobID == "" {
			return imported, skipped, errInvalid
		}
		if _, exists := m.byID[rec.JobID]; exists {
			skipped++
			continue
		}
		if rec.WriteID == "" {
			rec.WriteID = "wm-write-" + rec.JobID
		}
		if rec.AuthorityUserID == "" {
			rec.AuthorityUserID = "00000000-0000-7000-8000-000000000001"
		}
		m.byID[rec.JobID] = rec
		m.byIdem[rec.OrganizationID+"|"+rec.ProjectID+"|"+rec.IdempotencyKey] = rec.JobID
		imported++
	}
	return imported, skipped, nil
}

type PostgresJobStore struct {
	pool *pgxpool.Pool
}

func NewPostgresJobStore(pool *pgxpool.Pool) *PostgresJobStore {
	return &PostgresJobStore{pool: pool}
}

func (p *PostgresJobStore) Migrate(ctx context.Context) error {
	_, err := p.pool.Exec(ctx, migrationSQL)
	return err
}

func (p *PostgresJobStore) CreateOrGet(ctx context.Context, rec JobRecord) (JobRecord, error) {
	if rec.JobID == "" {
		rec.JobID = uuid.Must(uuid.NewV7()).String()
	}
	if rec.WriteID == "" {
		rec.WriteID = uuid.Must(uuid.NewV7()).String()
	}
	err := p.pool.QueryRow(ctx, `INSERT INTO world_mcp.reconstruct_jobs AS j
 (job_id, organization_id, authority_user_id, project_id, route, input_file_ids, prior_revision_id, idempotency_key, input_digest, write_id)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
 ON CONFLICT(organization_id, project_id, idempotency_key) DO UPDATE SET input_digest = excluded.input_digest
 WHERE j.input_digest = excluded.input_digest
 RETURNING job_id, write_id, state, stage, attempt, updated_at`,
		rec.JobID, rec.OrganizationID, rec.AuthorityUserID, rec.ProjectID, rec.Route, rec.InputFileIDs, rec.PriorRevisionID, rec.IdempotencyKey, rec.InputDigest, rec.WriteID,
	).Scan(&rec.JobID, &rec.WriteID, &rec.State, &rec.Stage, &rec.Attempt, &rec.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return JobRecord{}, errConflict
	}
	return rec, err
}

func (p *PostgresJobStore) Get(ctx context.Context, orgID, jobID string) (JobRecord, error) {
	var rec JobRecord
	err := p.pool.QueryRow(ctx, `SELECT job_id, organization_id, authority_user_id, project_id, route, input_file_ids,
 prior_revision_id, idempotency_key, input_digest, write_id, state, stage, attempt, coalesce(lease_id,''),
 result_json, coalesce(published_revision_id,''), coalesce(publish_key,''), coalesce(publish_expected,''), updated_at
 FROM world_mcp.reconstruct_jobs WHERE organization_id=$1 AND job_id=$2`, orgID, jobID).Scan(
		&rec.JobID, &rec.OrganizationID, &rec.AuthorityUserID, &rec.ProjectID, &rec.Route, &rec.InputFileIDs,
		&rec.PriorRevisionID, &rec.IdempotencyKey, &rec.InputDigest, &rec.WriteID, &rec.State, &rec.Stage,
		&rec.Attempt, &rec.LeaseID, &rec.ResultJSON, &rec.PublishedRevisionID, &rec.PublishKey, &rec.PublishExpected, &rec.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return JobRecord{}, errNotFound
	}
	return rec, err
}

func (p *PostgresJobStore) List(ctx context.Context, orgID string) ([]JobRecord, error) {
	rows, err := p.pool.Query(ctx, `SELECT job_id, organization_id, authority_user_id, project_id, route, input_file_ids,
 prior_revision_id, idempotency_key, input_digest, write_id, state, stage, attempt, coalesce(lease_id,''),
 result_json, coalesce(published_revision_id,''), coalesce(publish_key,''), coalesce(publish_expected,''), updated_at
 FROM world_mcp.reconstruct_jobs WHERE organization_id=$1 ORDER BY updated_at DESC LIMIT 200`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []JobRecord{}
	for rows.Next() {
		var rec JobRecord
		if err := rows.Scan(&rec.JobID, &rec.OrganizationID, &rec.AuthorityUserID, &rec.ProjectID, &rec.Route, &rec.InputFileIDs,
			&rec.PriorRevisionID, &rec.IdempotencyKey, &rec.InputDigest, &rec.WriteID, &rec.State, &rec.Stage,
			&rec.Attempt, &rec.LeaseID, &rec.ResultJSON, &rec.PublishedRevisionID, &rec.PublishKey, &rec.PublishExpected, &rec.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (p *PostgresJobStore) Cancel(ctx context.Context, orgID, jobID string) (JobRecord, error) {
	rec, err := p.Get(ctx, orgID, jobID)
	if err != nil {
		return JobRecord{}, err
	}
	if rec.State == "queued" || rec.State == "acquiring" || rec.State == "running" || rec.State == "validating" {
		err = p.pool.QueryRow(ctx, `UPDATE world_mcp.reconstruct_jobs SET state='cancelling', updated_at=now() WHERE organization_id=$1 AND job_id=$2 RETURNING state, updated_at`, orgID, jobID).Scan(&rec.State, &rec.UpdatedAt)
	}
	return rec, err
}

func (p *PostgresJobStore) UpdateState(ctx context.Context, jobID, state, stage, leaseID string, result json.RawMessage) error {
	var resArg any
	if len(result) > 0 {
		resArg = []byte(result)
	}
	tag, err := p.pool.Exec(ctx, `UPDATE world_mcp.reconstruct_jobs SET state=$2, stage=$3, lease_id=coalesce(nullif($4,''), lease_id), result_json=coalesce($5, result_json), updated_at=now() WHERE job_id=$1`, jobID, state, stage, leaseID, resArg)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errNotFound
	}
	return nil
}

func (p *PostgresJobStore) ReservePublish(ctx context.Context, orgID, jobID, publishKey, expectedRevision string) (JobRecord, error) {
	rec, err := p.Get(ctx, orgID, jobID)
	if err != nil {
		return JobRecord{}, err
	}
	if rec.State != "succeeded" {
		return JobRecord{}, errors.New("JOB_NOT_READY")
	}
	if rec.PublishKey != "" && (rec.PublishKey != publishKey || rec.PublishExpected != expectedRevision) {
		return JobRecord{}, errConflict
	}
	if rec.PublishKey == "" {
		_, err = p.pool.Exec(ctx, `UPDATE world_mcp.reconstruct_jobs SET publish_key=$3, publish_expected=$4, updated_at=now() WHERE organization_id=$1 AND job_id=$2`, orgID, jobID, publishKey, expectedRevision)
		if err != nil {
			return JobRecord{}, errConflict
		}
		rec.PublishKey = publishKey
		rec.PublishExpected = expectedRevision
	}
	return rec, nil
}

func (p *PostgresJobStore) MarkPublished(ctx context.Context, jobID, revisionID string) (JobRecord, error) {
	var out JobRecord
	err := p.pool.QueryRow(ctx, `UPDATE world_mcp.reconstruct_jobs SET published_revision_id=$2, updated_at=now()
 WHERE job_id=$1 AND (published_revision_id IS NULL OR published_revision_id=$2)
 RETURNING job_id, state, stage, attempt, coalesce(published_revision_id,''), updated_at`, jobID, revisionID).Scan(
		&out.JobID, &out.State, &out.Stage, &out.Attempt, &out.PublishedRevisionID, &out.UpdatedAt,
	)
	return out, err
}

func (p *PostgresJobStore) Delete(ctx context.Context, orgID, jobID string) error {
	tag, err := p.pool.Exec(ctx, `DELETE FROM world_mcp.reconstruct_jobs WHERE organization_id=$1 AND job_id=$2`, orgID, jobID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errNotFound
	}
	return nil
}

func (p *PostgresJobStore) Cleanup(ctx context.Context, orgID, projectID string, stale, failed, cancelled bool) (int64, error) {
	if !stale && !failed && !cancelled {
		return 0, nil
	}
	conds := []string{}
	if stale {
		conds = append(conds, `(state IN ('queued','acquiring','running','validating','cancelling') AND updated_at < now() - interval '30 minutes')`)
	}
	if failed {
		conds = append(conds, `state = 'failed'`)
	}
	if cancelled {
		conds = append(conds, `state = 'cancelled'`)
	}
	q := `DELETE FROM world_mcp.reconstruct_jobs WHERE organization_id=$1 AND (` + conds[0]
	for _, c := range conds[1:] {
		q += " OR " + c
	}
	q += ")"
	args := []any{orgID}
	if projectID != "" && projectID != "all" {
		q += ` AND project_id=$2`
		args = append(args, projectID)
	}
	tag, err := p.pool.Exec(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func (p *PostgresJobStore) ExportAll(ctx context.Context) ([]JobRecord, error) {
	rows, err := p.pool.Query(ctx, `SELECT job_id, organization_id, authority_user_id, project_id, route, input_file_ids,
 prior_revision_id, idempotency_key, input_digest, write_id, state, stage, attempt, coalesce(lease_id,''),
 result_json, coalesce(published_revision_id,''), coalesce(publish_key,''), coalesce(publish_expected,''), updated_at
 FROM world_mcp.reconstruct_jobs ORDER BY job_id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []JobRecord{}
	for rows.Next() {
		var rec JobRecord
		if err := rows.Scan(&rec.JobID, &rec.OrganizationID, &rec.AuthorityUserID, &rec.ProjectID, &rec.Route, &rec.InputFileIDs,
			&rec.PriorRevisionID, &rec.IdempotencyKey, &rec.InputDigest, &rec.WriteID, &rec.State, &rec.Stage,
			&rec.Attempt, &rec.LeaseID, &rec.ResultJSON, &rec.PublishedRevisionID, &rec.PublishKey, &rec.PublishExpected, &rec.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (p *PostgresJobStore) ImportIdempotent(ctx context.Context, records []JobRecord) (int, int, error) {
	imported, skipped := 0, 0
	for _, rec := range records {
		if rec.JobID == "" {
			return imported, skipped, fmt.Errorf("missing job_id")
		}
		if rec.WriteID == "" {
			rec.WriteID = "wm-write-" + rec.JobID
		}
		if rec.AuthorityUserID == "" {
			rec.AuthorityUserID = "00000000-0000-7000-8000-000000000001"
		}
		var resArg any
		if len(rec.ResultJSON) > 0 {
			resArg = []byte(rec.ResultJSON)
		}
		tag, err := p.pool.Exec(ctx, `INSERT INTO world_mcp.reconstruct_jobs
 (job_id, organization_id, authority_user_id, project_id, route, input_file_ids, prior_revision_id, idempotency_key, input_digest, write_id, state, stage, attempt, lease_id, result_json, published_revision_id, publish_key, publish_expected, updated_at)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,nullif($14,''),$15,nullif($16,''),nullif($17,''),nullif($18,''),$19)
 ON CONFLICT (job_id) DO NOTHING`,
			rec.JobID, rec.OrganizationID, rec.AuthorityUserID, rec.ProjectID, rec.Route, rec.InputFileIDs, rec.PriorRevisionID,
			rec.IdempotencyKey, rec.InputDigest, rec.WriteID, rec.State, rec.Stage, rec.Attempt, rec.LeaseID, resArg,
			rec.PublishedRevisionID, rec.PublishKey, rec.PublishExpected, rec.UpdatedAt,
		)
		if err != nil {
			return imported, skipped, err
		}
		if tag.RowsAffected() == 1 {
			imported++
		} else {
			skipped++
		}
	}
	return imported, skipped, nil
}
