package main

import (
	"context"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"
)

// Record the exact acquire body before leaving the allocation lock. An empty
// candidate array means unrestricted placement to Station, never "wait".
func planStageGPU(old StageSession, cooked StageCookStatus, inventory []string, peer *StageSession) StageSession {
	n := old.clone()
	if cooked.State == "ready" {
		n.Control.CookJob = cooked.Job
		n.Control.CookCacheKey = cooked.CacheKey
		n.Control.CookManifest = cooked.ManifestSHA256
	}
	n.Control.WaitingGPU = true
	var candidates []string
	for _, id := range inventory {
		if peer != nil && slices.Contains(peer.GPUUUIDs, id) {
			continue
		}
		if !slices.Contains(candidates, id) {
			candidates = append(candidates, id)
		}
	}
	if peer != nil && (len(peer.GPUUUIDs) == 0 || len(candidates) == 0) {
		return n
	}
	n.Control.CandidateGPUUUIDs = candidates
	n.Control.WaitingGPU = false
	n.State, n.ResourcesAllocated = StageAcquiring, true
	return n
}

func (m *MemoryStageStore) ReserveStageGPU(_ context.Context, seen StageSession, cooked StageCookStatus, inventory []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	old, e := m.tenantSession(seen.OrganizationID, seen.ProjectID, seen.SessionID)
	if e != nil {
		return e
	}
	if old.State != seen.State || old.Generation != seen.Generation {
		return nil
	}
	var peer *StageSession
	for _, other := range m.sessions {
		if other.SessionID != old.SessionID && other.ResourcesAllocated && !stageTerminal(other.State) {
			peer = &other
			break
		}
	}
	n := planStageGPU(old, cooked, inventory, peer)
	if sessionUnchanged(old, n) {
		return nil
	}
	return m.commit(old, n)
}

func (p *PostgresStageStore) ReserveStageGPU(ctx context.Context, seen StageSession, cooked StageCookStatus, inventory []string) error {
	return p.inTx(ctx, func(tx pgx.Tx) error {
		// Same lock order as OpenSession; never hold a DB lock over scheduler I/O.
		if _, e := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(74211058)`); e != nil {
			return e
		}
		old, e := lockSlotThenSession(ctx, tx, seen.OrganizationID, seen.ProjectID, seen.SessionID)
		if e != nil {
			return e
		}
		if old.State != seen.State || old.Generation != seen.Generation {
			return nil
		}
		var other StageSession
		var peer *StageSession
		e = tx.QueryRow(ctx, `SELECT gpu_uuids FROM studio.world_stage_sessions WHERE session_id<>$1 AND resources_allocated AND state NOT IN ('closed','failed') LIMIT 1`, old.SessionID).Scan(&other.GPUUUIDs)
		if e == nil {
			peer = &other
		} else if !errors.Is(e, pgx.ErrNoRows) {
			return e
		}
		n := planStageGPU(old, cooked, inventory, peer)
		if sessionUnchanged(old, n) {
			return nil
		}
		return writeStageSession(ctx, tx, old, n)
	})
}
