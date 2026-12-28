package main

import (
	"context"
	"errors"
	"fmt"
	"github.com/verdantflarehub/verdantflare-app-world/internal/world"
	"testing"
)

func TestDualStageAllocation(t *testing.T) {
	m := NewMemoryStageStore()
	ctx := context.Background()
	open := func(i int, rev string) (StageSession, bool, error) {
		id := fmt.Sprint(i)
		return m.OpenSession(ctx, StageSession{dual: true, RuntimeSlot: DefaultStageSlot, State: StageQueued, SessionID: id, IdempotencyKey: id, SetRevisionID: rev})
	}
	results := make(chan StageSession, 20)
	for i := 0; i < 20; i++ {
		go func(i int) {
			s, _, e := open(i, fmt.Sprint(i%2))
			if e != nil {
				t.Error(e)
			}
			results <- s
		}(i)
	}
	slots := map[string]string{}
	for i := 0; i < 20; i++ {
		s := <-results
		if old, ok := slots[s.RuntimeSlot]; ok && old != s.SessionID {
			t.Fatal("duplicate slot")
		}
		slots[s.RuntimeSlot] = s.SessionID
	}
	if len(slots) != 2 {
		t.Fatal(slots)
	}
	if _, _, e := open(21, "third"); !errors.Is(e, errStageRuntimeBusy) {
		t.Fatal(e)
	}
}

func TestStageFailuresDoNotOccupySlots(t *testing.T) {
	h := newStageHarness(t)
	m := h.store.(*MemoryStageStore)
	m.sessions["failed"] = StageSession{OrganizationID: h.org, SessionID: "failed", ProjectID: h.project, State: StageFailed, SetRevisionID: h.rev}
	v, e := h.cp.list(context.Background(), h.auth)
	if e != nil {
		t.Fatal(e)
	}
	result := v.(map[string]any)
	if result["occupied"] != 0 || len(result["items"].([]map[string]any)) != 1 {
		t.Fatal(result)
	}
	h.open("retry")
	v, e = h.cp.list(context.Background(), h.auth)
	if e != nil || len(v.(map[string]any)["items"].([]map[string]any)) != 1 {
		t.Fatal(e, v)
	}
}
func TestStageListHidesForeignSession(t *testing.T) {
	f := newStageHTTPFixture(t)
	f.streamingSession(t)
	for _, foreign := range []bool{false, true} {
		u := f.user
		if foreign {
			f.org = "01a2bb85-7b84-78d5-bba0-f58b6e2af6e5"
		}
		status, out, _ := f.post(t, "/api/v1/world/stage/list", u, map[string]any{}, nil)
		if status != 200 || out["occupied"] != float64(1) || (len(out["items"].([]any)) == 0) != foreign {
			t.Fatalf("%d %v", status, out)
		}
	}
}

func TestDualStageReclaimIsolation(t *testing.T) {
	ctx := context.Background()
	h, b := newStageHarness(t), newStageHarness(t)
	b.sched.gpus[0] = "GPU-29a56c24-484e-d51d-fac9-b141be9e24c6"
	b.cp.Store = h.store
	b.cp.Slot = secondSlot
	h.cp.Second = b.cp
	h.cp.GPUInventory = []string{h.sched.gpus[0], b.sched.gpus[0]}
	first := h.streaming("first")
	h.packages.src["rev-2"] = h.packages.src[h.rev]
	h.rev = "rev-2"
	second := h.streaming("second")
	if first.GPUUUIDs[0] == second.GPUUUIDs[0] || second.RuntimeSlot != secondSlot {
		t.Fatal("routing")
	}
	h.sched.nodeVerifyBad = true
	if _, e := h.cp.Close(ctx, h.auth, h.project, first.SessionID); e != nil {
		t.Fatal(e)
	}
	for i := 0; i < 4; i++ {
		if e := h.cp.ReconcileAll(ctx); e != nil {
			t.Fatal(e)
		}
	}
	a, _ := h.store.LoadSession(ctx, first.SessionID)
	other, _ := h.store.LoadSession(ctx, second.SessionID)
	if a.State != StageSealing || other.State != StageStreaming {
		t.Fatal(a.State, other.State)
	}
	if _, e := h.cp.Close(ctx, h.auth, h.project, second.SessionID); e != nil {
		t.Fatal(e)
	}
	h.stepUntil(second.SessionID, 6, stateIs(StageClosed))
	h.sched.nodeVerifyBad = false
	h.stepUntil(first.SessionID, 6, stateIs(StageClosed))
}

func TestWalkStopIsFencedWithoutCommand(t *testing.T) {
	ctx := context.Background()
	h := newStageHarness(t)
	s := h.streaming("walk")
	w := &WalkStop{SessionID: s.SessionID, CameraID: s.Control.Camera.CameraID, SeatGeneration: s.Control.Seat.Generation, Location: [3]float64{200, 300, 165}, Rotation: [4]float64{0, 0, 0, 1}}
	for i := 1; i <= 2; i++ {
		if _, e := h.cp.handleEvent(ctx, s, StageRuntimeEvent{Seq: int64(i), Type: "walk.stopped", Walk: w}); e != nil {
			t.Fatal(e)
		}
		n, _ := h.store.LoadSession(ctx, s.SessionID)
		if n.CommandSeq != s.CommandSeq || n.Control.Camera.PositionM != [3]float64{3, 1.65, -2} {
			t.Fatal(n.Control.Camera.PositionM)
		}
		w.SeatGeneration++
		w.Location[0] = 400
	}
}

func TestStageReadOnlyDirectorCannotDrive(t *testing.T) {
	f := newStageHTTPFixture(t)
	sid := f.streamingSession(t)
	projects := f.h.projects
	delete(projects.writable, f.h.org+"/"+f.h.project)
	body := map[string]any{"stage_session_id": sid, "offer_sdp": "v=0\r\n"}
	status, answer, _ := f.post(t, "/api/v1/world/stage/webrtc/session", f.user, body, nil)
	if status != 200 || answer["seat_role"] != "observer" || f.rt.calls[len(f.rt.calls)-1].CanWalk {
		t.Fatal(status, answer)
	}
	for path, req := range map[string]map[string]any{
		"close":         {"stage_session_id": sid},
		"control_light": {"stage_session_id": sid, "light_id": "top", "kelvin": 3000.0},
		"open":          {"project_id": f.h.project, "set_revision_id": f.h.rev, "idempotency_key": "denied"},
	} {
		status, _, _ := f.post(t, "/api/v1/world/stage/"+path, f.user, req, nil)
		if status != 404 {
			t.Fatalf("%s: %d", path, status)
		}
	}
	delete(projects.readable, f.h.org+"/"+f.h.project)
	_, out, _ := f.post(t, "/api/v1/world/stage/list", f.user, map[string]any{}, nil)
	if out["hidden"] != float64(1) || len(out["items"].([]any)) != 0 {
		t.Fatal(out)
	}
}

func TestStageAdmissionQueue(t *testing.T) {
	for _, mode := range []string{"concurrent", "busy", "inventory unavailable"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			h, b := newStageHarness(t), newStageHarness(t)
			b.sched.gpus[0] += "-other"
			b.cp.Store = h.store
			b.cp.Slot = secondSlot
			h.cp.Second = b.cp
			if mode != "inventory unavailable" {
				h.cp.GPUInventory = []string{h.sched.gpus[0], b.sched.gpus[0]}
			}
			first := h.open("first")
			h.packages.src["rev-2"] = h.packages.src[h.rev]
			h.rev = "rev-2"
			second := h.open("second")
			if mode == "concurrent" {
				done := make(chan error, 2)
				for _, s := range []StageSession{first, second} {
					go func(id string) { done <- h.cp.Step(ctx, id) }(s.SessionID)
				}
				for i := 0; i < 2; i++ {
					if e := <-done; e != nil {
						t.Fatal(e)
					}
				}
				a, _ := h.store.LoadSession(ctx, first.SessionID)
				c, _ := h.store.LoadSession(ctx, second.SessionID)
				if a.Control.WaitingGPU == c.Control.WaitingGPU {
					t.Fatal("must serialize before acquire")
				}
				if a.Control.WaitingGPU {
					first, second = second, first
					h.sched, b.sched = b.sched, h.sched
				}
				h.sched.queueFirst = 1
				if e := h.cp.ReconcileAll(ctx); e != nil {
					t.Fatal(e)
				}
				if b.sched.acquires != 0 || h.sched.acquires != 1 {
					t.Fatal("simultaneous requests")
				}
				h.sched.grantQueued()
			}
			h.stepUntil(first.SessionID, 12, stateIs(StageStreaming))
			if mode == "busy" {
				b.sched.queueFirst = 1
			}
			for i := 0; i < 3; i++ {
				if e := h.cp.Step(ctx, second.SessionID); e != nil {
					t.Fatal(e)
				}
			}
			s, _ := h.store.LoadSession(ctx, second.SessionID)
			if mode == "inventory unavailable" {
				if !s.Control.WaitingGPU || b.sched.acquires != 0 {
					t.Fatal("unrestricted second request")
				}
				if _, e := h.cp.Close(ctx, h.auth, h.project, first.SessionID); e != nil {
					t.Fatal(e)
				}
				h.stepUntil(first.SessionID, 8, stateIs(StageClosed))
			} else {
				if len(b.sched.lastCandidates) != 1 || b.sched.lastCandidates[0] != b.sched.gpus[0] {
					t.Fatal("incorrect candidate set")
				}
				if mode == "busy" {
					if s.LeaseState != "queued" || s.Control.Warmed {
						t.Fatal("busy GPU must queue")
					}
					b.sched.grantQueued()
				}
			}
			h.stepUntil(second.SessionID, 12, stateIs(StageStreaming))
		})
	}
}

func TestSceneProjectionRequiresProjectAccess(t *testing.T) {
	h := newStageHarness(t)
	h.streaming("list")
	calls := 0
	h.cp.SceneLookup = func(context.Context, Authority, StageSession) (world.WorldListItem, error) {
		calls++
		return world.WorldListItem{Name: "Studio", Preview: &world.File{ID: "cover"}}, nil
	}
	v, e := h.cp.list(context.Background(), h.auth)
	if e != nil {
		t.Fatal(e)
	}
	item := v.(map[string]any)["items"].([]map[string]any)[0]
	if item["name"] != "Studio" || item["preview"] == nil || item["fps"] != float64(55) || item["progress"] != nil {
		t.Fatal(item)
	}
	delete(h.projects.readable, h.org+"/"+h.project)
	v, e = h.cp.list(context.Background(), h.auth)
	if e != nil || calls != 1 || v.(map[string]any)["hidden"] != 1 {
		t.Fatal(e, v)
	}
}

func TestNoSecondEndpointsKeepSingleStageLifecycle(t *testing.T) {
	for _, key := range []string{"UE5_2_CONTROL_URL", "UE5_2_SUPERVISOR_URL", "UE5_2_RC_URL", "UE5_CONTROL_CA_FILE", "UE5_CA_FILE", "REPLAY_URL", "COOK_BASE_DIR", "COOK_BASE"} {
		t.Setenv("WORLD_STAGE_"+key, "")
	}
	for _, key := range []string{"CONTROL_URL", "SUPERVISOR_URL", "RC_URL"} {
		t.Setenv("WORLD_STAGE_UE5_"+key, "http://fixture.invalid")
	}
	t.Setenv("WORLD_STAGE_UE5_CONTROL_TOKEN", t.Name())
	t.Setenv("WORLD_STAGE_GPU_UUIDS", "ignored-without-second-endpoint")
	cp, e := stageFromEnv(nil, nil, nil)
	if e != nil || cp == nil || cp.Second != nil || len(cp.GPUInventory) > 0 || cp.PeakBudgetMiB != 0 || cp.slot() != DefaultStageSlot {
		t.Fatal("unexpected default configuration", e)
	}
	f := newStageHTTPFixture(t)
	// Retain the environment-derived config, replace I/O with the fixture.
	h := f.h
	cp.Store, cp.Projects, cp.Packages, cp.Artifacts = h.store, h.projects, h.packages, h.arts
	cp.Runtime, cp.Leases, cp.Engine, cp.Holds, cp.Now, cp.SceneLookup = f.rt, h.sched, h.engine, nil, h.clock.Now, nil
	h.cp, f.srv.stage = cp, cp
	sid := f.streamingSession(t)
	s, e := cp.Store.LoadSession(context.Background(), sid)
	if e != nil || s.RuntimeSlot != DefaultStageSlot || len(h.sched.lastCandidates) != 0 || s.Control.BudgetMiB != stageUnmeasuredBudgetMiB {
		t.Fatal("single-slot defaults changed", e)
	}
	status, out, _ := f.post(t, "/api/v1/world/stage/webrtc/session", f.user, map[string]any{"stage_session_id": sid, "offer_sdp": "v=0\r\ns=offer\r\n"}, nil)
	if status != 200 || out["seat_role"] != "director" || out["datachannel_label"] != "vf-stage-control" || out["answer_sdp"] == "" {
		t.Fatal(status, out)
	}
	status, out, _ = f.post(t, "/api/v1/world/stage/open", f.user, map[string]any{"project_id": h.project, "set_revision_id": h.rev, "idempotency_key": "different-key"}, nil)
	if status != 409 || errorCode(out) != "STAGE_RUNTIME_BUSY" || h.sched.acquires != 1 {
		t.Fatal(status, out)
	}
	status, out, _ = f.post(t, "/api/v1/world/stage/close", f.user, map[string]any{"stage_session_id": sid}, nil)
	if status != 200 || out["state"] != StageSealing {
		t.Fatal(status, out)
	}
	h.stepUntil(sid, 8, stateIs(StageClosed))
	if next := h.streaming("reuse-after-release"); next.RuntimeSlot != DefaultStageSlot || next.SessionID == sid {
		t.Fatal("slot not reusable")
	}
}
