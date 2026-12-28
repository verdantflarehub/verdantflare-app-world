package main

import "context"

func (cp *StageControlPlane) list(ctx context.Context, a Authority) (any, error) {
	sessions, e := cp.Store.ListActiveSessions(ctx)
	if e != nil {
		return nil, e
	}
	occupied := len(sessions)
	failures, e := cp.Store.ListStageFailures(ctx, a.OrganizationID)
	if e != nil {
		return nil, e
	}
	sessions = append(sessions, failures...)
	items := []map[string]any{}
	hidden := 0
	for _, s := range sessions {
		if s.OrganizationID != a.OrganizationID || cp.authorize(ctx, a, s.ProjectID, false) != nil {
			if !stageTerminal(s.State) {
				hidden++
			}
			continue
		}
		write := cp.authorize(ctx, a, s.ProjectID, true) == nil
		item := map[string]any{"session_id": s.SessionID, "project_id": s.ProjectID, "set_revision_id": s.SetRevisionID, "state": s.State, "created_at": s.CreatedAt, "runtime_slot": s.RuntimeSlot, "gpu_uuids": s.GPUUUIDs, "can_enter": s.State == StageStreaming, "can_close": write && s.State != StageSealing}
		if s.Control.WaitingGPU || s.State == StageAcquiring && s.LeaseGrantedAt == nil {
			item["progress"] = "等待显卡"
		}
		if s.State == StageFailed {
			delete(item, "gpu_uuids")
			delete(item, "runtime_slot")
			item["can_close"] = false
			item["can_retry"] = write
			item["reason"] = s.SealingReason
		}
		if h := s.Control.Hold; h != nil {
			item["hold_until"] = h.HoldUntil
		}
		items = append(items, item)
	}
	capacity := 1
	if cp.Second != nil {
		capacity = 2
	}
	return map[string]any{"items": items, "occupied": occupied, "hidden": hidden, "capacity": capacity}, nil
}
