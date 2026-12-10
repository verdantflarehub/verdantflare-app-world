package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
)

func TestStageOpenInvalidRigNeverTouchesScheduler(t *testing.T) {
	h := newStageHarness(t)
	glb := makeGLB(t, "WetAsphalt", "MudDecal")
	for name, mut := range map[string]func(map[string]any){
		"missing sha": func(d map[string]any) { delete(d["backdrop"].(map[string]any)["scene_glb"].(map[string]any), "sha256") },
		"traversal": func(d map[string]any) {
			d["backdrop"].(map[string]any)["scene_glb"].(map[string]any)["path"] = "../scene.glb"
		},
		"role": func(d map[string]any) { d["material_overrides"].([]any)[0].(map[string]any)["material_role"] = "fancy" },
	} {
		doc := validRigDoc(glb)
		mut(doc)
		h.packages.src["bad-"+name] = packageFor(t, doc, glb)
		_, err := h.cp.Open(context.Background(), h.auth, StageOpenRequest{ProjectID: h.project, SetRevisionID: "bad-" + name, IdempotencyKey: "k-" + name})
		se := asStageError(err)
		if se == nil || se.HTTPStatus != 422 || se.Code != "INVALID_STAGE_RIG" || se.FieldPath == "" {
			t.Fatalf("%s: expected 422 INVALID_STAGE_RIG with field path, got %v", name, err)
		}
	}
	if h.sched.acquires != 0 || len(h.engine.warms) != 0 {
		t.Fatal("invalid rig consumed a GPU lease or warmed a Pod")
	}
	if active, _ := h.store.ListActiveSessions(context.Background()); len(active) != 0 {
		t.Fatal("invalid rig created a session row")
	}
}

func TestStageOpenConcurrentSameKeyYieldsOneSessionLeaseAndPod(t *testing.T) {
	h := newStageHarness(t)
	const n = 20
	var wg sync.WaitGroup
	ids := make([]string, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res, err := h.cp.Open(context.Background(), h.auth, StageOpenRequest{ProjectID: h.project, SetRevisionID: h.rev, IdempotencyKey: "same-key"})
			ids[i], errs[i] = res.Session.SessionID, err
		}(i)
	}
	wg.Wait()
	for i := range ids {
		if errs[i] != nil || ids[i] != ids[0] {
			t.Fatalf("open %d: id=%s err=%v (want %s)", i, ids[i], errs[i], ids[0])
		}
	}
	// Concurrent reconcilers on the same session must not double-acquire/warm.
	var rw sync.WaitGroup
	for i := 0; i < 8; i++ {
		rw.Add(1)
		go func() {
			defer rw.Done()
			for j := 0; j < 6; j++ {
				_ = h.cp.Step(context.Background(), ids[0])
			}
		}()
	}
	rw.Wait()
	s := h.stepUntil(ids[0], 10, stateIs(StageStreaming))
	if h.sched.acquires != 1 || len(h.engine.warms) != 1 || len(h.sched.binds) != 1 {
		t.Fatalf("acquires=%d warms=%d binds=%d", h.sched.acquires, len(h.engine.warms), len(h.sched.binds))
	}
	if s.LeaseID == "" || s.PodUID != "pod-uid-1" {
		t.Fatal("bind target not persisted")
	}
}

func TestStageOpenIdempotencyConflictAndTenantScoping(t *testing.T) {
	h := newStageHarness(t)
	first := h.open("k1")
	_, err := h.cp.Open(context.Background(), h.auth, StageOpenRequest{ProjectID: h.project, SetRevisionID: h.rev, IdempotencyKey: "k1", IdleTimeoutSec: 30})
	if errCode(err) != "IDEMPOTENCY_CONFLICT" || asStageError(err).HTTPStatus != 409 {
		t.Fatal("same key different params not 409 IDEMPOTENCY_CONFLICT:", err)
	}
	// Another project with the same key cannot read the first project's session
	// and cannot co-tenant the single-replica runtime.
	other := uuid.NewString()
	h.projects.grant(h.org, other, true)
	_, err = h.cp.Open(context.Background(), h.auth, StageOpenRequest{ProjectID: other, SetRevisionID: h.rev, IdempotencyKey: "k1"})
	if errCode(err) != "STAGE_RUNTIME_BUSY" {
		t.Fatal("second project mixed into busy runtime:", err)
	}
	// Cross-organization and unauthorized callers are uniformly invisible.
	intruder := Authority{UserID: "x", OrganizationID: "org-b"}
	if _, err := h.cp.Status(context.Background(), intruder, h.project, first.SessionID); errCode(err) != "NOT_FOUND" {
		t.Fatal("cross-org status leaked:", err)
	}
	if _, err := h.cp.Close(context.Background(), intruder, h.project, first.SessionID); errCode(err) != "NOT_FOUND" {
		t.Fatal("cross-org close allowed:", err)
	}
	reader := Authority{UserID: "viewer", OrganizationID: "org-c"}
	ro := uuid.NewString()
	h.projects.grant("org-c", ro, false)
	if _, err := h.cp.Open(context.Background(), reader, StageOpenRequest{ProjectID: ro, SetRevisionID: h.rev, IdempotencyKey: "z"}); errCode(err) != "NOT_FOUND" {
		t.Fatal("read-only member opened a stage:", err)
	}
	if h.sched.acquires != 0 {
		t.Fatal("rejected callers caused GPU side effects")
	}
	if s, _ := h.store.GetSession(context.Background(), h.org, h.project, first.SessionID); s.State != StageQueued {
		t.Fatal("session mutated by rejected callers")
	}
}

func TestStageEnhancerOptimisticConcurrency(t *testing.T) {
	h := newStageHarness(t)
	s := h.streaming("k")
	spec := EnhancerSpec{Mode: "on", Passes: 2, Intensity: 0.85, LocalTone: 0.2, LocalStructure: 0.65, SplitX: 0.5}
	zero := int64(0)
	var ok, conflicts int32
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := h.cp.SetEnhancer(context.Background(), h.auth, h.project, s.SessionID, spec, &zero, fmt.Sprintf("client-%d", i))
			switch errCode(err) {
			case "":
				atomic.AddInt32(&ok, 1)
			case "ENHANCER_REVISION_CONFLICT":
				atomic.AddInt32(&conflicts, 1)
			default:
				t.Error("unexpected", err)
			}
		}(i)
	}
	wg.Wait()
	if ok != 1 || conflicts != 1 {
		t.Fatalf("same revision race: ok=%d conflicts=%d", ok, conflicts)
	}
	if _, err := h.cp.SetEnhancer(context.Background(), h.auth, h.project, s.SessionID, spec, nil, "no-rev"); errCode(err) != "EXPECTED_REVISION_REQUIRED" {
		t.Fatal("write without expected_revision accepted after revision exists:", err)
	}
	for _, bad := range []EnhancerSpec{
		{Mode: "turbo", Passes: 1}, {Mode: "on", Passes: 3}, {Mode: "on", Passes: 1, Intensity: 1.1},
		{Mode: "split", Passes: 1, SplitX: math.NaN()}, {Mode: "on", Passes: 1, LocalTone: -0.1},
	} {
		one := int64(1)
		if _, err := h.cp.SetEnhancer(context.Background(), h.auth, h.project, s.SessionID, bad, &one, ""); errCode(err) != "INVALID_ENHANCER_SPEC" {
			t.Fatalf("invalid spec %+v accepted: %v", bad, err)
		}
	}
	one := int64(1)
	e2 := spec
	e2.Transport = "e2"
	if _, err := h.cp.SetEnhancer(context.Background(), h.auth, h.project, s.SessionID, e2, &one, ""); errCode(err) != "ENHANCER_TRANSPORT_UNSUPPORTED" {
		t.Fatal("e2 transport not explicitly rejected:", err)
	}
	st, _ := h.cp.Status(context.Background(), h.auth, h.project, s.SessionID)
	caps := st.Enhancer.Capabilities
	if !caps.Available || caps.E2Status != StageE2Status || len(caps.SupportedTransports) != 2 || caps.SupportedTransports[1] != "e1" || caps.ActiveTransport != "e1" {
		t.Fatalf("dishonest capability negotiation: %+v", caps)
	}
	if st.Enhancer.ActiveMode != "on" || st.Enhancer.Revision != 1 || st.Enhancer.AppliedRevision != 1 {
		t.Fatalf("enhancer state %+v", st.Enhancer)
	}
}

func TestStageEnhancerUnavailableStartsInE0AndRejectsOn(t *testing.T) {
	h := newStageHarness(t)
	h.runtime.identity.Enhancer.Available = false
	h.runtime.identity.Enhancer.Reason = "NGX_MOUNT_MISSING"
	res, err := h.cp.Open(context.Background(), h.auth, StageOpenRequest{ProjectID: h.project, SetRevisionID: h.rev, IdempotencyKey: "k", InitialEnhancer: &EnhancerSpec{Mode: "on", Passes: 1, Intensity: 1, SplitX: 0.5}})
	if err != nil {
		t.Fatal(err)
	}
	s := h.stepUntil(res.Session.SessionID, 10, stateIs(StageStreaming))
	caps := s.Control.Enhancer.Capabilities
	if caps.Available || caps.ActiveTransport != "e0" || len(caps.SupportedTransports) != 1 || caps.UnavailableReason != "NGX_MOUNT_MISSING" {
		t.Fatalf("unavailable NGX not negotiated honestly: %+v", caps)
	}
	if s.Control.Enhancer.ActiveMode != "off" {
		t.Fatal("enhancement claimed active without NGX")
	}
	for _, mode := range []string{"on", "split"} {
		_, err := h.cp.SetEnhancer(context.Background(), h.auth, h.project, s.SessionID, EnhancerSpec{Mode: mode, Passes: 1, Intensity: 1, SplitX: 0.5}, nil, "")
		if errCode(err) != "ENHANCER_UNAVAILABLE" {
			t.Fatalf("mode %s on E0-only runtime: %v", mode, err)
		}
	}
	if s2, _ := h.store.LoadSession(context.Background(), s.SessionID); s2.State != StageStreaming {
		t.Fatal("unavailable enhancer broke the session")
	}
}

func TestStageCloseRaceWithControlNeverResurrects(t *testing.T) {
	h := newStageHarness(t)
	s := h.streaming("k")
	var wg sync.WaitGroup
	var applied int32
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			k := 3000.0 + float64(i)*100
			_, err := h.cp.ControlLight(context.Background(), h.auth, h.project, s.SessionID, "top", StageLightPatch{Kelvin: &k}, fmt.Sprintf("c-%d", i))
			if err == nil {
				atomic.AddInt32(&applied, 1)
			} else if c := errCode(err); c != "STAGE_SESSION_CLOSING" && c != "STALE_GENERATION" {
				t.Error("unexpected control error:", err)
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, err := h.cp.Close(context.Background(), h.auth, h.project, s.SessionID); err != nil {
			t.Error("close:", err)
		}
	}()
	wg.Wait()
	after, _ := h.store.LoadSession(context.Background(), s.SessionID)
	if after.State != StageSealing {
		t.Fatal("close did not fence the session:", after.State)
	}
	cmds, _ := h.store.ListCommands(context.Background(), h.org, h.project, s.SessionID)
	for _, c := range cmds {
		if c.Status == "applied" && c.Generation != s.Generation {
			t.Fatal("command applied under a non-streaming generation")
		}
	}
	k := 4000.0
	if _, err := h.cp.ControlLight(context.Background(), h.auth, h.project, s.SessionID, "top", StageLightPatch{Kelvin: &k}, "late"); errCode(err) != "STAGE_SESSION_CLOSING" {
		t.Fatal("late control during sealing not refused:", err)
	}
	if _, err := h.cp.SetEnhancer(context.Background(), h.auth, h.project, s.SessionID, DefaultEnhancerSpec(), nil, ""); errCode(err) != "STAGE_SESSION_CLOSING" {
		t.Fatal("late enhancer during sealing not refused:", err)
	}
	h.stepUntil(s.SessionID, 10, stateIs(StageClosed))
	if _, err := h.cp.ControlLight(context.Background(), h.auth, h.project, s.SessionID, "top", StageLightPatch{Kelvin: &k}, "after"); errCode(err) != "STAGE_SESSION_CLOSED" {
		t.Fatal("control after close not refused:", err)
	}
	if len(h.engine.warms) != 1 {
		t.Fatal("closed session warmed a ghost Pod")
	}
}

func TestStageCommandIdempotencyAndSequencing(t *testing.T) {
	h := newStageHarness(t)
	s := h.streaming("k")
	k := 2700.0
	r1, err := h.cp.ControlLight(context.Background(), h.auth, h.project, s.SessionID, "top", StageLightPatch{Kelvin: &k}, "dup")
	if err != nil {
		t.Fatal(err)
	}
	r2, err := h.cp.ControlLight(context.Background(), h.auth, h.project, s.SessionID, "top", StageLightPatch{Kelvin: &k}, "dup")
	if err != nil || !r2.Replayed || r2.CommandSeq != r1.CommandSeq || *r2.AppliedFrameID != *r1.AppliedFrameID {
		t.Fatal("idempotent replay re-executed", r1, r2, err)
	}
	k2 := 8000.0
	if _, err := h.cp.ControlLight(context.Background(), h.auth, h.project, s.SessionID, "top", StageLightPatch{Kelvin: &k2}, "dup"); errCode(err) != "IDEMPOTENCY_CONFLICT" {
		t.Fatal("same key different body accepted:", err)
	}
	if n := len(h.runtime.applied); n != 1 {
		t.Fatal("runtime executed duplicates:", n)
	}
	if _, err := h.cp.ControlLight(context.Background(), h.auth, h.project, s.SessionID, "ghost", StageLightPatch{Kelvin: &k}, ""); errCode(err) != "UNKNOWN_LIGHT" {
		t.Fatal("unknown light accepted:", err)
	}
	nan := math.NaN()
	if _, err := h.cp.ControlLight(context.Background(), h.auth, h.project, s.SessionID, "top", StageLightPatch{Intensity: &nan}, ""); errCode(err) != "INVALID_LIGHT_PATCH" {
		t.Fatal("NaN intensity accepted:", err)
	}
	// Lost runtime acknowledgement: command stays pending and the retry with
	// the same key resumes the identical (generation, seq) body.
	h.runtime.applyErr = errors.New("rc timeout")
	k3 := 5000.0
	if _, err := h.cp.ControlLight(context.Background(), h.auth, h.project, s.SessionID, "top", StageLightPatch{Kelvin: &k3}, "retry"); errCode(err) != "RUNTIME_UNAVAILABLE" {
		t.Fatal(err)
	}
	h.runtime.applyErr = nil
	r3, err := h.cp.ControlLight(context.Background(), h.auth, h.project, s.SessionID, "top", StageLightPatch{Kelvin: &k3}, "retry")
	if err != nil || !r3.Replayed || r3.Status != "applied" {
		t.Fatal("pending command not resumed:", r3, err)
	}
	cmds, _ := h.store.ListCommands(context.Background(), h.org, h.project, s.SessionID)
	last := int64(0)
	for _, c := range cmds {
		if c.CommandSeq <= last {
			t.Fatal("command_seq not monotonic")
		}
		last = c.CommandSeq
	}
	// Runtime receipt for the wrong sequence is rejected, never accepted.
	h.runtime.badReceipt = true
	if _, err := h.cp.ControlLight(context.Background(), h.auth, h.project, s.SessionID, "top", StageLightPatch{Kelvin: &k}, "bad"); errCode(err) != "RUNTIME_RECEIPT_MISMATCH" {
		t.Fatal("mismatched receipt accepted:", err)
	}
}

func TestStageSequenceLightsKeepsLockedLightsUntouched(t *testing.T) {
	h := newStageHarness(t)
	s := h.streaming("k")
	on := true
	lm := 1500.0
	cues := []StageSequenceCue{{LightID: "lamp1", FrameOffset: 0, Patch: StageLightPatch{Enabled: &on, Intensity: &lm}}, {LightID: "sun", FrameOffset: 24, Patch: StageLightPatch{Enabled: &on}}}
	if _, err := h.cp.SequenceLights(context.Background(), h.auth, h.project, s.SessionID, cues, []string{"top"}, 72, 24, ""); err != nil {
		t.Fatal(err)
	}
	locked := []StageSequenceCue{{LightID: "top", FrameOffset: 0, Patch: StageLightPatch{Enabled: &on}}}
	if _, err := h.cp.SequenceLights(context.Background(), h.auth, h.project, s.SessionID, locked, []string{"top"}, 72, 24, ""); errCode(err) != "LIGHT_LOCKED" {
		t.Fatal("locked light modified:", err)
	}
	unordered := []StageSequenceCue{{LightID: "lamp1", FrameOffset: 30, Patch: StageLightPatch{Enabled: &on}}, {LightID: "sun", FrameOffset: 10, Patch: StageLightPatch{Enabled: &on}}}
	if _, err := h.cp.SequenceLights(context.Background(), h.auth, h.project, s.SessionID, unordered, nil, 72, 24, ""); errCode(err) != "INVALID_SEQUENCE" {
		t.Fatal("unordered cues accepted:", err)
	}
	st, _ := h.store.LoadSession(context.Background(), s.SessionID)
	if st.Control.Lights["top"].Kelvin != 3200 || !st.Control.Lights["lamp1"].Enabled {
		t.Fatal("sequence state wrong", st.Control.Lights)
	}
}

func TestStageDirectorSeatSplitX(t *testing.T) {
	h := newStageHarness(t)
	s := h.streaming("k")
	ctx := context.Background()
	if err := h.cp.SplitX(ctx, h.org, h.project, s.SessionID, "observer", 1, 1, 0.4); errCode(err) != "DIRECTOR_SEAT_REQUIRED" {
		t.Fatal("observer split_x accepted:", err)
	}
	for _, x := range []float64{math.NaN(), math.Inf(1), -0.01, 1.01} {
		if err := h.cp.SplitX(ctx, h.org, h.project, s.SessionID, "director-1", 1, 1, x); errCode(err) != "INVALID_SPLIT_X" {
			t.Fatalf("invalid x %v accepted: %v", x, err)
		}
	}
	for seq, x := range []float64{0.15, 0.85, 0.50} {
		if err := h.cp.SplitX(ctx, h.org, h.project, s.SessionID, "director-1", 1, int64(seq+1), x); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.cp.SplitX(ctx, h.org, h.project, s.SessionID, "director-1", 1, 2, 0.3); errCode(err) != "SPLIT_SEQ_REPLAY" {
		t.Fatal("seq replay accepted:", err)
	}
	if n := h.cp.FlushSplitX(ctx); n != 1 || h.runtime.splits[len(h.runtime.splits)-1] != 0.50 {
		t.Fatal("split_x not coalesced to the latest value", n, h.runtime.splits)
	}
	seat, err := h.cp.TransferDirector(ctx, h.auth, h.project, s.SessionID, "director-2", "")
	if err != nil || seat.Generation != 2 || seat.DirectorUserID != "director-2" {
		t.Fatal("transfer failed", seat, err)
	}
	if err := h.cp.SplitX(ctx, h.org, h.project, s.SessionID, "director-1", 1, 10, 0.2); errCode(err) != "DIRECTOR_SEAT_REQUIRED" {
		t.Fatal("old director kept authority after transfer:", err)
	}
	if err := h.cp.SplitX(ctx, h.org, h.project, s.SessionID, "director-2", 1, 10, 0.2); errCode(err) != "DIRECTOR_SEAT_REQUIRED" {
		t.Fatal("stale seat generation accepted:", err)
	}
	if err := h.cp.SplitX(ctx, h.org, h.project, s.SessionID, "director-2", 2, 1, 0.2); err != nil {
		t.Fatal("new director rejected:", err)
	}
	if _, err := h.cp.TransferDirector(ctx, h.auth, h.project, s.SessionID, "director-3", ""); errCode(err) != "DIRECTOR_SEAT_REQUIRED" {
		t.Fatal("non-director transferred the seat:", err)
	}
	if _, err := h.cp.Close(ctx, h.auth, h.project, s.SessionID); err != nil {
		t.Fatal(err)
	}
	if err := h.cp.SplitX(ctx, h.org, h.project, s.SessionID, "director-2", 2, 2, 0.3); errCode(err) != "STAGE_SESSION_CLOSING" {
		t.Fatal("split_x after sealing accepted:", err)
	}
}

func TestStageSetCameraCutRequestsHistoryReset(t *testing.T) {
	h := newStageHarness(t)
	s := h.streaming("k")
	r, err := h.cp.SetCamera(context.Background(), h.auth, h.project, s.SessionID, "cam_b", nil, "cut", "")
	if err != nil || !r.HistoryReset {
		t.Fatal("cut without history_reset", r, err)
	}
	last := h.runtime.applied[len(h.runtime.applied)-1]
	if !last.HistoryReset || last.Camera == nil || last.Camera.CameraID != "cam_b" {
		t.Fatal("runtime did not receive history_reset=1", last)
	}
	r, err = h.cp.SetCamera(context.Background(), h.auth, h.project, s.SessionID, "cam_a", nil, "spline", "")
	if err != nil || r.HistoryReset {
		t.Fatal("spline should not reset history", r, err)
	}
	if _, err := h.cp.SetCamera(context.Background(), h.auth, h.project, s.SessionID, "nope", nil, "cut", ""); errCode(err) != "UNKNOWN_CAMERA" {
		t.Fatal(err)
	}
	bad := StageCameraState{PositionM: [3]float64{0, 1, 0}, RotationXYZW: [4]float64{0, 0, 0, 1}, SensorWidthMM: 36, SensorHeightMM: 20, FocalLengthMM: -1, ClipNearM: 0.1, ClipFarM: 10}
	if _, err := h.cp.SetCamera(context.Background(), h.auth, h.project, s.SessionID, "", &bad, "cut", ""); errCode(err) != "INVALID_CAMERA" {
		t.Fatal(err)
	}
}
