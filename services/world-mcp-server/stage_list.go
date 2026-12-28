package main

import (
	"context"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/verdantflarehub/verdantflare-app-world/internal/world"
	"time"
)

type stageSceneLookup func(context.Context, Authority, StageSession) (world.WorldListItem, error)

func stageLookupFromPool(db *pgxpool.Pool) stageSceneLookup {
	return func(ctx context.Context, a Authority, s StageSession) (world.WorldListItem, error) {
		return world.StageScene(ctx, db, world.Principal{OrganizationID: a.OrganizationID, SubjectID: a.UserID, RequestID: a.RequestID}, s.ProjectID, s.SetRevisionID, s.Control.AssetHint)
	}
}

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
		if cp.SceneLookup != nil {
			if scene, err := cp.SceneLookup(ctx, a, s); err == nil {
				item["name"] = scene.Name
				item["asset_id"] = scene.AssetID
				item["asset_version_id"] = scene.HeadVersionID
				if scene.Preview != nil {
					item["preview"] = scene.Preview
				}
			}
		}
		if rt := cp.target(s).Runtime; s.State == StageStreaming && rt != nil {
			sample, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			t, err := rt.Telemetry(sample)
			cancel()
			if err == nil && t.FPS > 0 {
				item["fps"] = t.FPS
			}
		}
		if progress := stageProgress(s); progress != "" {
			item["progress"] = progress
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

func stageProgress(s StageSession) string {
	switch s.State {
	case StageQueued, StageCooking:
		if s.Control.WaitingGPU {
			return "等待显卡"
		}
		if s.State == StageCooking {
			return "正在打包场景"
		}
		return "正在准备片场"
	case StageAcquiring:
		if s.LeaseGrantedAt == nil {
			return "等待显卡"
		}
		return "正在启动 UE5"
	}
	return ""
}
