package main

import "context"

func (cp *StageControlPlane) list(ctx context.Context, a Authority) (any, error) {
	sessions, e := cp.Store.ListActiveSessions(ctx)
	if e != nil {
		return nil, e
	}
	items := []map[string]any{}
	for _, s := range sessions {
		if s.OrganizationID != a.OrganizationID || cp.authorize(ctx, a, s.ProjectID, false) != nil {
			continue
		}
		write := cp.authorize(ctx, a, s.ProjectID, true) == nil
		item := map[string]any{"session_id": s.SessionID, "project_id": s.ProjectID, "set_revision_id": s.SetRevisionID, "state": s.State, "created_at": s.CreatedAt, "runtime_slot": s.RuntimeSlot, "gpu_uuids": s.GPUUUIDs, "can_enter": s.State == StageStreaming, "can_close": write && s.State != StageSealing && seatRole(s.Control.Seat, a.UserID) == "director"}
		if h := s.Control.Hold; h != nil {
			item["hold_until"] = h.HoldUntil
		}
		items = append(items, item)
	}
	capacity := 1
	if cp.Second != nil {
		capacity = 2
	}
	return map[string]any{"items": items, "occupied": len(sessions), "capacity": capacity}, nil
}
