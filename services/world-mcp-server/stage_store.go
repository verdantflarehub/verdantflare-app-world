package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"
)

// StageStore is the authoritative stage ledger. Every mutating call runs in a
// single transaction with the fixed lock order
//
//	runtime slot reservation -> organization/project idempotency record ->
//	session row -> take / command rows
//
// and never holds a database lock across external HTTP or GPU calls: callers
// persist an intent, release the transaction, perform the side effect and then
// accept the receipt with a generation / fencing CAS in a new transaction.
type StageStore interface {
	// OpenSession reserves the runtime slot and creates the session, or replays
	// the existing session for the same (org, project, idempotency_key).
	OpenSession(ctx context.Context, s StageSession) (StageSession, bool, error)
	GetSession(ctx context.Context, orgID, projectID, sessionID string) (StageSession, error)
	// LoadSession is used by the reconciler, which is not tenant scoped.
	LoadSession(ctx context.Context, sessionID string) (StageSession, error)
	ListActiveSessions(ctx context.Context) ([]StageSession, error)
	ReserveStageGPU(context.Context, StageSession, StageCookStatus, []string) error
	ListStageFailures(ctx context.Context, org string) ([]StageSession, error)
	MutateSession(ctx context.Context, orgID, projectID, sessionID string, fn func(*StageSession) error) (StageSession, error)
	AppendCommand(ctx context.Context, orgID, projectID, sessionID string, cmd StageCommand, fn func(*StageSession, *StageCommand) error) (StageSession, StageCommand, bool, error)
	SettleCommand(ctx context.Context, orgID, projectID, sessionID string, seq int64, fn func(*StageSession, *StageCommand) error) (StageSession, StageCommand, error)
	ListCommands(ctx context.Context, orgID, projectID, sessionID string) ([]StageCommand, error)
	ReserveTake(ctx context.Context, take StageTake, fn func(*StageSession) error) (StageTake, bool, error)
	UpdateTake(ctx context.Context, orgID, projectID, takeID string, fn func(*StageTake) error) (StageTake, error)
	GetTake(ctx context.Context, orgID, projectID, takeID string) (StageTake, error)
	GetTakeByKey(ctx context.Context, orgID, projectID, sessionID, key string) (StageTake, error)
}

// sessionUnchanged reports a no-op mutation (e.g. idempotent close on a
// terminal session), which must not be written.
func sessionUnchanged(a, b StageSession) bool {
	ra, ea := json.Marshal(a)
	rb, eb := json.Marshal(b)
	return ea == nil && eb == nil && bytes.Equal(ra, rb)
}

func validateCommandSettle(old, next StageCommand) error {
	if old.Status != "pending" {
		return fmt.Errorf("%w: settled command is immutable", errStageInvalidStorage)
	}
	if old.CommandSeq != next.CommandSeq || old.Generation != next.Generation || old.Kind != next.Kind || old.IdempotencyKey != next.IdempotencyKey || old.RequestDigest != next.RequestDigest || !bytes.Equal(old.Payload, next.Payload) {
		return fmt.Errorf("%w: command request is immutable", errStageInvalidStorage)
	}
	switch next.Status {
	case "pending", "rejected", "superseded":
	case "applied":
		if next.AppliedFrameID == nil || next.AppliedAt == nil {
			return fmt.Errorf("%w: applied command requires frame and time", errStageInvalidStorage)
		}
	default:
		return fmt.Errorf("%w: unknown command status", errStageInvalidStorage)
	}
	return nil
}

func validateTakeUpdate(old, next StageTake) error {
	if old.State != "sealing" {
		return fmt.Errorf("%w: %s take is immutable", errStageInvalidStorage, old.State)
	}
	if old.TakeID != next.TakeID || old.SessionID != next.SessionID || old.OrganizationID != next.OrganizationID || old.ProjectID != next.ProjectID ||
		old.IdempotencyKey != next.IdempotencyKey || old.RequestDigest != next.RequestDigest || old.WriteID != next.WriteID ||
		!bytes.Equal(old.Payload, next.Payload) || old.SHA256 != next.SHA256 || old.SizeBytes != next.SizeBytes ||
		old.StartFrame != next.StartFrame || old.EndFrame != next.EndFrame || old.LookReproducibility != next.LookReproducibility {
		return fmt.Errorf("%w: take content is immutable", errStageInvalidStorage)
	}
	switch next.State {
	case "sealed":
		if next.ArtifactID == "" || next.ArtifactStoreID == "" || next.ArtifactVersionID == "" || next.SealedAt == nil {
			return fmt.Errorf("%w: sealed take requires artifact reference", errStageInvalidStorage)
		}
	case "failed":
	default:
		return fmt.Errorf("%w: invalid take transition", errStageInvalidStorage)
	}
	return nil
}

// MemoryStageStore is a fully serialized in-process implementation with the
// same invariants as migration 0030 (used for tests and single-node dev).
type MemoryStageStore struct {
	mu       sync.Mutex
	sessions map[string]StageSession
	commands map[string][]StageCommand
	takes    map[string]StageTake
	slots    map[string]string
	now      func() time.Time

	replayOnce  sync.Once
	replayStore *memoryReplays
}

func NewMemoryStageStore() *MemoryStageStore {
	return &MemoryStageStore{sessions: map[string]StageSession{}, commands: map[string][]StageCommand{}, takes: map[string]StageTake{}, slots: map[string]string{}, now: time.Now}
}

func (m *MemoryStageStore) tenantSession(orgID, projectID, sessionID string) (StageSession, error) {
	s, ok := m.sessions[sessionID]
	if !ok || s.OrganizationID != orgID || s.ProjectID != projectID {
		return StageSession{}, errStageNotFound
	}
	return s, nil
}

func (m *MemoryStageStore) OpenSession(_ context.Context, s StageSession) (StageSession, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ex := range m.sessions {
		if ex.OrganizationID == s.OrganizationID && ex.ProjectID == s.ProjectID && ex.IdempotencyKey == s.IdempotencyKey {
			if ex.InputDigest != s.InputDigest {
				return StageSession{}, false, errStageIdemConflict
			}
			return ex.clone(), true, nil
		}
	}
	if s.dual {
		for _, ex := range m.sessions {
			if ex.OrganizationID == s.OrganizationID && ex.ProjectID == s.ProjectID && ex.SetRevisionID == s.SetRevisionID && !stageTerminal(ex.State) {
				return ex.clone(), true, nil
			}
		}
		if m.slots[s.RuntimeSlot] != "" {
			s.RuntimeSlot = secondSlot
		}
	}
	if holder := m.slots[s.RuntimeSlot]; holder != "" {
		return StageSession{}, false, errStageRuntimeBusy
	}
	if _, dup := m.sessions[s.SessionID]; dup {
		return StageSession{}, false, fmt.Errorf("%w: duplicate session id", errStageInvalidStorage)
	}
	if s.State != StageQueued || s.ResourcesAllocated || s.NeverAllocated || len(s.CleanupReceipt) > 0 {
		return StageSession{}, false, fmt.Errorf("%w: session must start queued", errStageInvalidStorage)
	}
	now := m.now().UTC()
	s.CreatedAt, s.UpdatedAt = now, now
	m.sessions[s.SessionID] = s.clone()
	m.slots[s.RuntimeSlot] = s.SessionID
	return s.clone(), false, nil
}

func (m *MemoryStageStore) GetSession(_ context.Context, orgID, projectID, sessionID string) (StageSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.tenantSession(orgID, projectID, sessionID)
	if err != nil {
		return StageSession{}, err
	}
	return s.clone(), nil
}

func (m *MemoryStageStore) LoadSession(_ context.Context, sessionID string) (StageSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok {
		return StageSession{}, errStageNotFound
	}
	return s.clone(), nil
}

func (m *MemoryStageStore) ListStageFailures(_ context.Context, org string) ([]StageSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	latest := map[[2]string]StageSession{}
	for _, s := range m.sessions {
		if s.OrganizationID != org {
			continue
		}
		k := [2]string{s.ProjectID, s.SetRevisionID}
		old, ok := latest[k]
		if !ok || s.CreatedAt.After(old.CreatedAt) || s.CreatedAt.Equal(old.CreatedAt) && s.SessionID > old.SessionID {
			latest[k] = s
		}
	}
	var rows []StageSession
	for _, s := range latest {
		if s.State == StageFailed {
			rows = append(rows, s.clone())
		}
	}
	return rows, nil
}

func (m *MemoryStageStore) ListActiveSessions(_ context.Context) ([]StageSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []StageSession{}
	for _, s := range m.sessions {
		if !stageTerminal(s.State) {
			out = append(out, s.clone())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SessionID < out[j].SessionID })
	return out, nil
}

func (m *MemoryStageStore) commit(old, next StageSession) error {
	if err := validateStageUpdate(old, next); err != nil {
		return err
	}
	next.UpdatedAt = m.now().UTC()
	m.sessions[next.SessionID] = next.clone()
	if stageTerminal(next.State) && m.slots[next.RuntimeSlot] == next.SessionID {
		delete(m.slots, next.RuntimeSlot)
	}
	return nil
}

func (m *MemoryStageStore) MutateSession(_ context.Context, orgID, projectID, sessionID string, fn func(*StageSession) error) (StageSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	old, err := m.tenantSession(orgID, projectID, sessionID)
	if err != nil {
		return StageSession{}, err
	}
	next := old.clone()
	if err := fn(&next); err != nil {
		return old.clone(), err
	}
	if sessionUnchanged(old, next) {
		return old.clone(), nil
	}
	if err := m.commit(old, next); err != nil {
		return StageSession{}, err
	}
	return next.clone(), nil
}

func (m *MemoryStageStore) AppendCommand(_ context.Context, orgID, projectID, sessionID string, cmd StageCommand, fn func(*StageSession, *StageCommand) error) (StageSession, StageCommand, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	old, err := m.tenantSession(orgID, projectID, sessionID)
	if err != nil {
		return StageSession{}, StageCommand{}, false, err
	}
	if cmd.IdempotencyKey != "" {
		for _, ex := range m.commands[sessionID] {
			if ex.Kind == cmd.Kind && ex.IdempotencyKey == cmd.IdempotencyKey {
				if ex.RequestDigest != cmd.RequestDigest {
					return StageSession{}, StageCommand{}, false, errStageIdemConflict
				}
				return old.clone(), ex.clone(), true, nil
			}
		}
	}
	next := old.clone()
	cmd.OrganizationID, cmd.ProjectID, cmd.SessionID = orgID, projectID, sessionID
	cmd.CommandSeq = next.CommandSeq + 1
	cmd.Generation = next.Generation
	if cmd.Status == "" {
		cmd.Status = "pending"
	}
	if err := fn(&next, &cmd); err != nil {
		return old.clone(), StageCommand{}, false, err
	}
	next.CommandSeq = cmd.CommandSeq
	if err := m.commit(old, next); err != nil {
		return StageSession{}, StageCommand{}, false, err
	}
	cmd.CreatedAt = m.now().UTC()
	m.commands[sessionID] = append(m.commands[sessionID], cmd.clone())
	return next.clone(), cmd.clone(), false, nil
}

func (m *MemoryStageStore) SettleCommand(_ context.Context, orgID, projectID, sessionID string, seq int64, fn func(*StageSession, *StageCommand) error) (StageSession, StageCommand, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	old, err := m.tenantSession(orgID, projectID, sessionID)
	if err != nil {
		return StageSession{}, StageCommand{}, err
	}
	idx := -1
	for i, c := range m.commands[sessionID] {
		if c.CommandSeq == seq {
			idx = i
		}
	}
	if idx < 0 {
		return StageSession{}, StageCommand{}, errStageNotFound
	}
	oldCmd := m.commands[sessionID][idx].clone()
	next := old.clone()
	nextCmd := oldCmd.clone()
	if err := fn(&next, &nextCmd); err != nil {
		return old.clone(), oldCmd, err
	}
	if err := validateCommandSettle(oldCmd, nextCmd); err != nil {
		return StageSession{}, StageCommand{}, err
	}
	if !stageTerminal(old.State) {
		if err := m.commit(old, next); err != nil {
			return StageSession{}, StageCommand{}, err
		}
	}
	m.commands[sessionID][idx] = nextCmd.clone()
	return next.clone(), nextCmd.clone(), nil
}

func (m *MemoryStageStore) ListCommands(_ context.Context, orgID, projectID, sessionID string) ([]StageCommand, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.tenantSession(orgID, projectID, sessionID); err != nil {
		return nil, err
	}
	out := make([]StageCommand, 0, len(m.commands[sessionID]))
	for _, c := range m.commands[sessionID] {
		out = append(out, c.clone())
	}
	return out, nil
}

func (m *MemoryStageStore) ReserveTake(_ context.Context, take StageTake, fn func(*StageSession) error) (StageTake, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	old, err := m.tenantSession(take.OrganizationID, take.ProjectID, take.SessionID)
	if err != nil {
		return StageTake{}, false, err
	}
	for _, ex := range m.takes {
		if ex.OrganizationID == take.OrganizationID && ex.ProjectID == take.ProjectID && ex.SessionID == take.SessionID && ex.IdempotencyKey == take.IdempotencyKey {
			if ex.RequestDigest != take.RequestDigest {
				return StageTake{}, false, errStageIdemConflict
			}
			return ex.clone(), true, nil
		}
	}
	if _, dup := m.takes[take.TakeID]; dup {
		return StageTake{}, false, fmt.Errorf("%w: duplicate take id", errStageInvalidStorage)
	}
	next := old.clone()
	if fn != nil {
		if err := fn(&next); err != nil {
			return StageTake{}, false, err
		}
		if !stageTerminal(old.State) {
			if err := m.commit(old, next); err != nil {
				return StageTake{}, false, err
			}
		}
	}
	if take.State != "sealing" {
		return StageTake{}, false, fmt.Errorf("%w: take must start sealing", errStageInvalidStorage)
	}
	take.CreatedAt = m.now().UTC()
	m.takes[take.TakeID] = take.clone()
	return take.clone(), false, nil
}

func (m *MemoryStageStore) UpdateTake(_ context.Context, orgID, projectID, takeID string, fn func(*StageTake) error) (StageTake, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	old, ok := m.takes[takeID]
	if !ok || old.OrganizationID != orgID || old.ProjectID != projectID {
		return StageTake{}, errStageNotFound
	}
	next := old.clone()
	if err := fn(&next); err != nil {
		return old.clone(), err
	}
	if err := validateTakeUpdate(old, next); err != nil {
		return StageTake{}, err
	}
	m.takes[takeID] = next.clone()
	return next.clone(), nil
}

func (m *MemoryStageStore) GetTake(_ context.Context, orgID, projectID, takeID string) (StageTake, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.takes[takeID]
	if !ok || t.OrganizationID != orgID || t.ProjectID != projectID {
		return StageTake{}, errStageNotFound
	}
	return t.clone(), nil
}

func (m *MemoryStageStore) GetTakeByKey(_ context.Context, orgID, projectID, sessionID, key string) (StageTake, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.takes {
		if t.OrganizationID == orgID && t.ProjectID == projectID && t.SessionID == sessionID && t.IdempotencyKey == key {
			return t.clone(), nil
		}
	}
	return StageTake{}, errStageNotFound
}
