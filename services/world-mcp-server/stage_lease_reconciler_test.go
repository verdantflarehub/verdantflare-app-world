package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func cleanup(t *testing.T, s StageSession) stageCleanupReceipt {
	t.Helper()
	var rc stageCleanupReceipt
	if err := json.Unmarshal(s.CleanupReceipt, &rc); err != nil {
		t.Fatal("cleanup receipt unreadable:", err)
	}
	return rc
}

func TestStageFullLifecycleUserCloseSettlesWithinDeadline(t *testing.T) {
	h := newStageHarness(t)
	s := h.streaming("k")
	if s.FencingToken <= 0 || len(s.GPUUUIDs) != 1 || s.BoundAt == nil || s.LeaseGrantedAt == nil {
		t.Fatalf("streaming session lacks lease identity: %+v", s)
	}
	bind := h.sched.binds[0]
	if bind.ActualGPUUUIDs[0] != h.sched.gpus[0] || bind.PodUID != "pod-uid-1" || bind.BootID != "boot-1" || bind.FencingToken != s.FencingToken {
		t.Fatal("bind-target did not carry the actual GPU and triple", bind)
	}
	if _, err := h.cp.Close(context.Background(), h.auth, h.project, s.SessionID); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(5 * time.Second)
	done := h.stepUntil(s.SessionID, 6, stateIs(StageClosed))
	rc := cleanup(t, done)
	if rc.LeaseState != "released" || rc.ReclaimMode != "container_exited" || !rc.PodGone || !rc.WorkerSettled || !rc.ScaledToZero || !rc.WithinDeadline || rc.BindTarget["pod_uid"] != "pod-uid-1" {
		t.Fatalf("receipt %+v", rc)
	}
	rel := h.sched.releases[0]
	if !rel.WorkerSettled || rel.ReclaimMode != "container_exited" || rel.PodUID != "pod-uid-1" || rel.ReclaimProof["mode"] != "container_exited" {
		t.Fatal("release did not use the container_exited path", rel)
	}
	if len(h.engine.reclaims) != 1 || h.engine.reclaims[0] != s.LeaseID {
		t.Fatal("reclaim not sent with leaseId", h.engine.reclaims)
	}
	if _, err := h.cp.Close(context.Background(), h.auth, h.project, s.SessionID); err != nil {
		t.Fatal("close not idempotent on closed session:", err)
	}
}

func TestStageQueuedLeaseNeverWarms(t *testing.T) {
	h := newStageHarness(t)
	h.sched.queueFirst = 1
	s := h.open("k")
	h.stepUntil(s.SessionID, 3, func(s StageSession) bool { return s.LeaseID != "" })
	for i := 0; i < 4; i++ {
		_ = h.cp.Step(context.Background(), s.SessionID)
	}
	if len(h.engine.warms) != 0 {
		t.Fatal("202 queued lease warmed the runtime")
	}
	cur, _ := h.store.LoadSession(context.Background(), s.SessionID)
	if cur.LeaseGrantedAt != nil || cur.State != StageAcquiring || cur.LeaseState != "queued" {
		t.Fatalf("queued lease treated as granted: %+v", cur)
	}
	h.sched.grantQueued()
	h.stepUntil(s.SessionID, 6, stateIs(StageStreaming))
	if len(h.engine.warms) != 1 || h.sched.acquires != 1 {
		t.Fatal("grant path wrong", h.engine.warms, h.sched.acquires)
	}
}

func TestStageQueuedLeaseCloseAbortsUnstarted(t *testing.T) {
	h := newStageHarness(t)
	h.sched.queueFirst = 1
	s := h.open("k")
	h.stepUntil(s.SessionID, 3, func(s StageSession) bool { return s.LeaseID != "" })
	if _, err := h.cp.Close(context.Background(), h.auth, h.project, s.SessionID); err != nil {
		t.Fatal(err)
	}
	done := h.stepUntil(s.SessionID, 4, stateIs(StageClosed))
	if rc := cleanup(t, done); rc.ReclaimMode != "abort_unstarted" || rc.LeaseState != "released" {
		t.Fatalf("queued lease not aborted: %+v", rc)
	}
	if len(h.engine.reclaims) != 0 || len(h.engine.warms) != 0 {
		t.Fatal("never-warmed lease touched the deployment")
	}
}

func TestStageCloseBeforeAllocationFinishesNeverAllocated(t *testing.T) {
	h := newStageHarness(t)
	s := h.open("k")
	if _, err := h.cp.Close(context.Background(), h.auth, h.project, s.SessionID); err != nil {
		t.Fatal(err)
	}
	done := h.stepUntil(s.SessionID, 2, stateIs(StageClosed))
	if !done.NeverAllocated || done.ResourcesAllocated || h.sched.acquires != 0 {
		t.Fatalf("never-allocated close wrong: %+v", done)
	}
}

func TestStageBindDeadlineFromFirstGrantIsNotExtendedByHeartbeat(t *testing.T) {
	h := newStageHarness(t)
	h.runtime.identity.Ready = false
	s := h.open("k")
	h.stepUntil(s.SessionID, 5, func(s StageSession) bool { return s.Control.Warmed })
	for i := 0; i < 6; i++ {
		h.clock.Advance(10 * time.Second)
		_ = h.cp.Step(context.Background(), s.SessionID)
	}
	h.clock.Advance(2 * time.Second)
	sealed := h.stepUntil(s.SessionID, 2, stateIs(StageSealing))
	if sealed.SealingReason != SealBindDeadline {
		t.Fatal("unexpected sealing reason", sealed.SealingReason)
	}
	if len(h.sched.binds) != 0 || h.sched.heartbeats != 0 {
		t.Fatal("bound or heartbeated an unbound lease")
	}
	done := h.stepUntil(s.SessionID, 6, stateIs(StageFailed))
	if done.FailureReason != "UNBOUND_BIND_DEADLINE" || len(done.CleanupReceipt) == 0 {
		t.Fatal("bind deadline not failed with receipt", done.FailureReason)
	}
}

func TestStageWrongGPUAndExit77FailClosed(t *testing.T) {
	t.Run("identity GPU mismatch", func(t *testing.T) {
		h := newStageHarness(t)
		h.runtime.identity.GPUUUIDs = []string{"GPU-other"}
		s := h.open("k")
		sealed := h.stepUntil(s.SessionID, 6, stateIs(StageSealing))
		if sealed.SealingReason != SealGPUMismatch || len(h.sched.binds) != 0 {
			t.Fatal("wrong GPU was bound", sealed.SealingReason)
		}
		h.stepUntil(s.SessionID, 6, stateIs(StageFailed))
	})
	t.Run("exit 77 before bind", func(t *testing.T) {
		h := newStageHarness(t)
		code := 77
		h.runtime.identity.ExitCode = &code
		s := h.open("k")
		sealed := h.stepUntil(s.SessionID, 6, stateIs(StageSealing))
		if sealed.FailureReason != "RUNTIME_EXIT_77_GPU_UUID_MISMATCH" {
			t.Fatal(sealed.FailureReason)
		}
		h.stepUntil(s.SessionID, 6, stateIs(StageFailed))
	})
	t.Run("process killed while streaming", func(t *testing.T) {
		h := newStageHarness(t)
		s := h.streaming("k")
		code := 137
		h.runtime.push(StageRuntimeEvent{Type: "process.exited", ExitCode: &code, FrameID: 900})
		sealed := h.stepUntil(s.SessionID, 2, stateIs(StageSealing))
		if sealed.SealingReason != SealRuntimeExited {
			t.Fatal(sealed.SealingReason)
		}
		done := h.stepUntil(s.SessionID, 6, stateIs(StageFailed))
		if cleanup(t, done).LeaseState != "released" {
			t.Fatal("killed runtime not settled")
		}
	})
	t.Run("protocol skew", func(t *testing.T) {
		h := newStageHarness(t)
		h.runtime.identity.ProtocolVersion = "stage-runtime/v0"
		s := h.open("k")
		sealed := h.stepUntil(s.SessionID, 6, stateIs(StageSealing))
		if sealed.SealingReason != SealProtocolMismatch || len(h.sched.binds) != 0 {
			t.Fatal("protocol skew not rejected", sealed.SealingReason)
		}
	})
}

func TestStageIdleTimeoutIgnoresSchedulerHeartbeats(t *testing.T) {
	h := newStageHarness(t)
	res, err := h.cp.Open(context.Background(), h.auth, StageOpenRequest{ProjectID: h.project, SetRevisionID: h.rev, IdempotencyKey: "k", IdleTimeoutSec: 45})
	if err != nil {
		t.Fatal(err)
	}
	s := h.stepUntil(res.Session.SessionID, 10, stateIs(StageStreaming))
	for i := 0; i < 2; i++ {
		h.clock.Advance(21 * time.Second)
		if err := h.cp.Step(context.Background(), s.SessionID); err != nil {
			t.Fatal(err)
		}
	}
	if h.sched.heartbeats < 2 {
		t.Fatal("scheduler heartbeat not sent", h.sched.heartbeats)
	}
	cur, _ := h.store.LoadSession(context.Background(), s.SessionID)
	if !cur.LastActivityAt.Equal(s.LastActivityAt) {
		t.Fatal("scheduler heartbeat refreshed business idle")
	}
	h.clock.Advance(4 * time.Second)
	sealed := h.stepUntil(s.SessionID, 2, stateIs(StageSealing))
	if sealed.SealingReason != SealIdleTimeout {
		t.Fatal(sealed.SealingReason)
	}
	done := h.stepUntil(s.SessionID, 6, stateIs(StageClosed))
	if !cleanup(t, done).PodGone {
		t.Fatal("idle close not settled")
	}
}

func TestStageUserActivityExtendsIdleAndDefaultIs300(t *testing.T) {
	h := newStageHarness(t)
	s := h.streaming("k")
	if s.IdleTimeoutSec != 300 {
		t.Fatal("default idle timeout", s.IdleTimeoutSec)
	}
	h.clock.Advance(290 * time.Second)
	if err := h.cp.Touch(context.Background(), h.auth, h.project, s.SessionID); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(200 * time.Second)
	h.sched.mu.Lock()
	h.sched.mu.Unlock()
	if err := h.cp.Step(context.Background(), s.SessionID); err != nil {
		t.Fatal(err)
	}
	if cur, _ := h.store.LoadSession(context.Background(), s.SessionID); cur.State != StageStreaming {
		t.Fatal("touch did not extend idle:", cur.State, cur.SealingReason)
	}
}

func TestStageHeartbeatVersionConflictRereadsLease(t *testing.T) {
	h := newStageHarness(t)
	s := h.streaming("k")
	h.sched.conflictOnce["heartbeat"] = true
	h.clock.Advance(21 * time.Second)
	if err := h.cp.Step(context.Background(), s.SessionID); err != nil {
		t.Fatal(err)
	}
	cur, _ := h.store.LoadSession(context.Background(), s.SessionID)
	lease, _ := h.sched.Get(context.Background(), s.LeaseID)
	if cur.State != StageStreaming || h.sched.heartbeats != 1 || cur.LeaseVersion != lease.Version {
		t.Fatalf("409 not recovered by GET reread: state=%s hb=%d ver=%d/%d", cur.State, h.sched.heartbeats, cur.LeaseVersion, lease.Version)
	}
}

func TestStageHeartbeatUsesFenceFromPhysicalGPUBind(t *testing.T) {
	h := newStageHarness(t)
	s := h.open("bind-fence")
	s = h.stepUntil(s.SessionID, 8, func(s StageSession) bool { return s.LeaseGrantedAt != nil })
	oldFence := s.FencingToken
	h.sched.gpus = append(h.sched.gpus, "GPU-second")
	h.runtime.identity.GPUUUIDs = []string{"GPU-second"}
	s = h.stepUntil(s.SessionID, 6, stateIs(StageStreaming))
	if s.FencingToken == oldFence {
		t.Fatal("session retained its pre-bind fence")
	}
	h.clock.Advance(21 * time.Second)
	if err := h.cp.Step(context.Background(), s.SessionID); err != nil || h.sched.heartbeats != 1 {
		t.Fatalf("first heartbeat after bind: %v, count %d", err, h.sched.heartbeats)
	}
}

func TestStageLeaseExpiryFencesAndWaitsForPodExit(t *testing.T) {
	h := newStageHarness(t)
	s := h.streaming("k")
	h.sched.expire(s.LeaseID)
	h.clock.Advance(21 * time.Second)
	sealed := h.stepUntil(s.SessionID, 2, stateIs(StageSealing))
	if sealed.SealingReason != SealLeaseExpired {
		t.Fatal(sealed.SealingReason)
	}
	k := 5000.0
	if _, err := h.cp.ControlLight(context.Background(), h.auth, h.project, s.SessionID, "top", StageLightPatch{Kelvin: &k}, ""); errCode(err) != "STAGE_SESSION_CLOSING" {
		t.Fatal(err)
	}
	h.engine.podLinger = true
	for i := 0; i < 3; i++ {
		_ = h.cp.Step(context.Background(), s.SessionID)
	}
	if cur, _ := h.store.LoadSession(context.Background(), s.SessionID); cur.State != StageSealing {
		t.Fatal("expired lease closed while the Pod still runs")
	}
	h.engine.mu.Lock()
	h.engine.podLinger, h.engine.ready = false, 0
	h.engine.mu.Unlock()
	done := h.stepUntil(s.SessionID, 4, stateIs(StageFailed))
	if rc := cleanup(t, done); rc.LeaseState != "expired" || !rc.PodGone {
		t.Fatalf("expired settlement receipt %+v", rc)
	}
}

func TestStageQuarantinedReleaseStaysSealingAndMarksOverdue(t *testing.T) {
	h := newStageHarness(t)
	s := h.streaming("k")
	h.sched.nodeVerifyBad = true
	if _, err := h.cp.Close(context.Background(), h.auth, h.project, s.SessionID); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		h.clock.Advance(20 * time.Second)
		if err := h.cp.Step(context.Background(), s.SessionID); err != nil {
			t.Fatal(err)
		}
	}
	cur, _ := h.store.LoadSession(context.Background(), s.SessionID)
	if cur.State != StageSealing || !cur.Control.Reclaim.Overdue || cur.Control.Reclaim.LastError == "" {
		t.Fatalf("unverified node reported as settled: %+v", cur.Control.Reclaim)
	}
	h.sched.nodeVerifyBad = false
	done := h.stepUntil(s.SessionID, 3, stateIs(StageClosed))
	if cleanup(t, done).WithinDeadline {
		t.Fatal("late settlement reported within deadline")
	}
}

func TestStageReleaseVersionConflictAndLostResponseRecover(t *testing.T) {
	h := newStageHarness(t)
	s := h.streaming("k")
	h.sched.conflictOnce["release"] = true
	if _, err := h.cp.Close(context.Background(), h.auth, h.project, s.SessionID); err != nil {
		t.Fatal(err)
	}
	done := h.stepUntil(s.SessionID, 6, stateIs(StageClosed))
	if len(h.sched.releases) != 1 {
		t.Fatal("release count", len(h.sched.releases))
	}
	if cleanup(t, done).LeaseState != "released" {
		t.Fatal("release after 409 not settled")
	}
}

func TestStageRestartResumesWithoutSecondAcquireOrPod(t *testing.T) {
	h := newStageHarness(t)
	s := h.open("k")
	h.stepUntil(s.SessionID, 3, func(s StageSession) bool { return s.Control.Warmed })
	// Control plane process restarts: brand new instance, same durable store.
	h.cp = h.newControlPlane()
	h.stepUntil(s.SessionID, 6, stateIs(StageStreaming))
	h.cp = h.newControlPlane()
	h.clock.Advance(21 * time.Second)
	if err := h.cp.Step(context.Background(), s.SessionID); err != nil {
		t.Fatal(err)
	}
	if h.sched.acquires != 1 || len(h.engine.warms) != 1 || len(h.sched.binds) != 1 || h.sched.heartbeats != 1 {
		t.Fatalf("restart duplicated side effects: acquires=%d warms=%d binds=%d hb=%d", h.sched.acquires, len(h.engine.warms), len(h.sched.binds), h.sched.heartbeats)
	}
	// Restart during sealing also resumes the same lease.
	if _, err := h.cp.Close(context.Background(), h.auth, h.project, s.SessionID); err != nil {
		t.Fatal(err)
	}
	h.cp = h.newControlPlane()
	h.stepUntil(s.SessionID, 6, stateIs(StageClosed))
	if len(h.sched.releases) != 1 {
		t.Fatal("restart during sealing released twice or not at all")
	}
}

func TestStageRuntimeUnreachableSealsAfterGrace(t *testing.T) {
	h := newStageHarness(t)
	s := h.streaming("k")
	h.runtime.eventsErr = errDependency
	_ = h.cp.Step(context.Background(), s.SessionID)
	h.clock.Advance(31 * time.Second)
	sealed := h.stepUntil(s.SessionID, 2, stateIs(StageSealing))
	if sealed.FailureReason != "RUNTIME_UNREACHABLE" {
		t.Fatal(sealed.FailureReason)
	}
}

func TestStageFallbackCooldownAndRecoveryHistoryReset(t *testing.T) {
	h := newStageHarness(t)
	s := h.streaming("k")
	spec := EnhancerSpec{Mode: "on", Passes: 2, Intensity: 0.85, LocalTone: 0.2, LocalStructure: 0.65, SplitX: 0.5}
	zero := int64(0)
	if _, err := h.cp.SetEnhancer(context.Background(), h.auth, h.project, s.SessionID, spec, &zero, ""); err != nil {
		t.Fatal(err)
	}
	h.runtime.push(StageRuntimeEvent{Type: "enhancer.fallback", Reason: "SIDECAR_EXITED", FrameID: 500, FromMode: "on", ActiveMode: "off", WorkerGeneration: 1})
	if err := h.cp.Step(context.Background(), s.SessionID); err != nil {
		t.Fatal(err)
	}
	cur, _ := h.store.LoadSession(context.Background(), s.SessionID)
	es := cur.Control.Enhancer
	if es.ActiveMode != "off" || !es.Fallback.Active || es.Fallback.Reason != "SIDECAR_EXITED" || !es.Fallback.CooldownUntil.Equal(h.clock.Now().Add(10*time.Second)) {
		t.Fatalf("fallback not locked: %+v", es)
	}
	// Replaying the same event must not double count.
	_ = h.cp.Step(context.Background(), s.SessionID)
	if cur, _ = h.store.LoadSession(context.Background(), s.SessionID); cur.Control.Enhancer.Fallback.Count != 1 {
		t.Fatal("fallback event applied twice")
	}
	one := int64(1)
	if _, err := h.cp.SetEnhancer(context.Background(), h.auth, h.project, s.SessionID, spec, &one, ""); errCode(err) != "ENHANCER_COOLDOWN" {
		t.Fatal("re-enable inside cooldown not refused:", err)
	}
	h.clock.Advance(10 * time.Second)
	r, err := h.cp.SetEnhancer(context.Background(), h.auth, h.project, s.SessionID, spec, &one, "re-enable")
	if err != nil {
		t.Fatal(err)
	}
	last := h.runtime.applied[len(h.runtime.applied)-1]
	if !last.Recover || !last.HistoryReset || last.WorkerGeneration != 2 || r.Enhancer.ActiveMode != "off" {
		t.Fatalf("recovery not issued with new worker generation + history reset: %+v / %+v", last, r.Enhancer)
	}
	// Stale recovery from the old worker is ignored.
	h.runtime.push(StageRuntimeEvent{Type: "enhancer.recovered", FrameID: 700, WorkerGeneration: 1})
	_ = h.cp.Step(context.Background(), s.SessionID)
	if cur, _ = h.store.LoadSession(context.Background(), s.SessionID); cur.Control.Enhancer.ActiveMode != "off" {
		t.Fatal("stale worker recovery accepted")
	}
	h.runtime.push(StageRuntimeEvent{Type: "enhancer.recovered", FrameID: 720, WorkerGeneration: 2})
	_ = h.cp.Step(context.Background(), s.SessionID)
	cur, _ = h.store.LoadSession(context.Background(), s.SessionID)
	if cur.Control.Enhancer.ActiveMode != "on" || cur.Control.Enhancer.Fallback.Active {
		t.Fatalf("recovery not applied: %+v", cur.Control.Enhancer)
	}
	cmds, _ := h.store.ListCommands(context.Background(), h.org, h.project, s.SessionID)
	lastCmd := cmds[len(cmds)-1]
	if lastCmd.Kind != "enhancer_recover" || lastCmd.Status != "applied" || !lastCmd.HistoryReset || *lastCmd.AppliedFrameID != 720 {
		t.Fatalf("recovery record %+v", lastCmd)
	}
}
