package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"
)

type fakeWorkloadEngine struct {
	*fakeEngine
	mu        sync.Mutex
	workloads []string
}

func (e *fakeWorkloadEngine) WarmWorkload(ctx context.Context, leaseID, workload string) error {
	e.mu.Lock()
	e.workloads = append(e.workloads, "warm:"+workload)
	e.mu.Unlock()
	return e.fakeEngine.Warm(ctx, leaseID)
}

func (e *fakeWorkloadEngine) ReclaimWorkload(ctx context.Context, leaseID, workload string) (StageReclaimResult, error) {
	e.mu.Lock()
	e.workloads = append(e.workloads, "reclaim:"+workload)
	e.mu.Unlock()
	return e.fakeEngine.Reclaim(ctx, leaseID)
}

type fakeCycles struct {
	mu       sync.Mutex
	gpu      string
	ready    bool
	started  []string
	pkgs     []string
	state    string
	done     int
	errText  string
	receipt  json.RawMessage
	startErr error
	tracks   [][]dlss5TrackEntry
}

func (c *fakeCycles) Identity(context.Context) (CyclesIdentity, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return CyclesIdentity{ProtocolVersion: CyclesProtocol, Ready: c.ready, PodUID: "11111111-2222-3333-4444-555555555555",
		ContainerID: "pod-11111111-2222-3333-4444-555555555555-cycles", BootID: "boot-1", GPUUUIDs: []string{c.gpu}}, nil
}

func (c *fakeCycles) StartJob(_ context.Context, jobID, pkgID string, _ json.RawMessage, _ string, samples int, track []dlss5TrackEntry) (CyclesJob, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.startErr != nil {
		return CyclesJob{Code: "TAKE_PACKAGE_MISMATCH"}, c.startErr
	}
	if samples != 4096 {
		return CyclesJob{Code: "INVALID_ARGUMENT"}, fmt.Errorf("%w: samples", errInvalid)
	}
	c.started = append(c.started, jobID)
	c.pkgs = append(c.pkgs, pkgID)
	c.tracks = append(c.tracks, track)
	c.state = "running"
	return CyclesJob{JobID: jobID, State: "running"}, nil
}

func (c *fakeCycles) Job(_ context.Context, jobID string) (CyclesJob, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return CyclesJob{JobID: jobID, State: c.state, FramesDone: c.done, FrameCount: 3, Error: c.errText, Receipt: c.receipt}, nil
}

type fakeReplayFiles struct{ files map[string][]byte }

func (f *fakeReplayFiles) Fetch(_ context.Context, _ string, rel string, max int64) ([]byte, error) {
	b, ok := f.files[rel]
	if !ok {
		return nil, errNotFound
	}
	if int64(len(b)) > max {
		return nil, errInvalid
	}
	return b, nil
}

type replayFixture struct {
	clock    *fakeClock
	store    *MemoryStageStore
	leases   *fakeScheduler
	engine   *fakeWorkloadEngine
	cycles   *fakeCycles
	files    *fakeReplayFiles
	arts     *fakeArtifacts
	sched    *ReplayScheduler
	projects *fakeProjects
	job      StageReplay
}

func newReplayFixture(t *testing.T, look string) *replayFixture {
	t.Helper()
	clock := newFakeClock()
	store := NewMemoryStageStore()
	store.now = clock.Now
	leases := newFakeScheduler(clock)
	engine := &fakeWorkloadEngine{fakeEngine: &fakeEngine{sched: leases}}
	frames := map[string][]byte{"cycles/master.mp4": []byte("mp4-bytes"), "cycles/receipt.json": []byte(`{"renderer":"blender-cycles"}`)}
	type fr struct {
		Index   int    `json:"index"`
		FrameID int64  `json:"frame_id"`
		PNG     string `json:"png"`
		SHA256  string `json:"sha256"`
	}
	var list []fr
	for i := 0; i < 3; i++ {
		name := fmt.Sprintf("frame_%04d.png", i)
		data := []byte("png-" + name)
		frames["cycles/frames/"+name] = data
		list = append(list, fr{Index: i, FrameID: int64(450 + 3*i), PNG: name, SHA256: sha256Hex(data)})
	}
	doc := map[string]any{"frames": list, "video": map[string]any{"path": "master.mp4", "sha256": sha256Hex([]byte("mp4-bytes"))}, "ue5_started": false, "pak_read": false}
	var manifest *dlss5TakeSequenceManifest
	if look == LookCyclesPlusDLSS5 {
		// A19: the same Cycles job enhanced its frames; plus frames and master sit next to the raw ones.
		frames["cycles/master_plus.mp4"] = []byte("mp4-plus")
		var plusFrames []map[string]any
		var track []dlss5TrackEntry
		for _, f := range list {
			data := []byte("plus-" + f.PNG)
			frames["cycles/plus_frames/"+f.PNG] = data
			plusFrames = append(plusFrames, map[string]any{"index": f.Index, "frame_id": f.FrameID, "enabled": true, "ngx_status": 0,
				"png": f.PNG, "sha256": sha256Hex(data)})
			track = append(track, dlss5TrackEntry{FrameID: int64(f.Index), Enabled: true, Preset: StagePreset, Passes: 2, Intensity: 0.85, LocalStructure: 0.5})
		}
		doc["enhancement"] = map[string]any{"frames": plusFrames, "video": map[string]any{"path": "master_plus.mp4", "sha256": sha256Hex([]byte("mp4-plus"))}}
		manifest = &dlss5TakeSequenceManifest{Mode: "take_sequence", Passes: 2, Width: 1920, Height: 1080, TakeID: "take_1", EnhancerTrack: track}
	}
	receipt, _ := json.Marshal(doc)
	cycles := &fakeCycles{gpu: leases.gpus[0], ready: true, receipt: receipt}
	f := &replayFixture{clock: clock, store: store, leases: leases, engine: engine, cycles: cycles, files: &fakeReplayFiles{files: frames}, arts: newFakeArtifacts()}
	f.arts.strictPrincipal = true
	f.projects = newFakeProjects()
	f.sched = &ReplayScheduler{Store: store, Takes: store, Leases: leases, Engine: engine, Cycles: cycles, Files: f.files, Artifacts: f.arts,
		BasePackage: "VFStageBase_v1", PeakBudgetMiB: 16384, LeaseTTL: 90, Now: clock.Now}
	org, project := "01a0fbf9-0a33-7c31-90d0-a51e3b0a9781", "01a26367-b5b8-7d6e-8804-93bb8521199c"
	f.projects.grant(org, project, true)
	f.sched.Projects = f.projects
	payload := json.RawMessage(`{"frame_count":3}`)
	store.takes["take_1"] = StageTake{OrganizationID: org, ProjectID: project, SessionID: "stg_1", TakeID: "take_1", State: "sealed", LookReproducibility: look,
		Payload: payload, SHA256: sha256Hex(payload)}
	plan, _ := json.Marshal(StageReplayPlan{ReplayJobID: "rpl_" + fmt.Sprintf("%032x", 1), OrganizationID: org, ProjectID: project, RequestedBy: "01a0fbf9-0000-7000-8000-000000000001",
		TakeID: "take_1", TakeSHA256: sha256Hex(payload), Look: look, QualityProfile: "master", RuntimeSlot: "world-stage-ue5",
		Cycles: stageReplayCycles{Samples: 4096, Width: 1920, Height: 1080}, SetRevisionID: "rev-1", SceneGLBSHA256: "aa", StageRigSHA256: "bb", FrameCount: 3, FPS: 24,
		DLSS5Manifest: manifest})
	job, created, err := store.CreateReplay(context.Background(), StageReplay{OrganizationID: org, ProjectID: project, ReplayJobID: "rpl_" + fmt.Sprintf("%032x", 1),
		TakeID: "take_1", IdempotencyKey: "rp-1", RequestDigest: sha256Hex([]byte("rp-1")), LookReproducibility: look, QualityProfile: "master", Plan: plan, RuntimeSlot: "world-stage-ue5"})
	if err != nil || !created {
		t.Fatalf("create replay: %v %v", created, err)
	}
	f.job = job
	return f
}

func (f *replayFixture) step(t *testing.T, n int) StageReplay {
	t.Helper()
	for i := 0; i < n; i++ {
		if err := f.sched.Step(context.Background()); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		f.clock.Advance(time.Second)
	}
	r, err := f.store.GetReplay(context.Background(), f.job.OrganizationID, f.job.ProjectID, f.job.ReplayJobID)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestReplaySchedulerRendersPublishesAndReleasesTheLease(t *testing.T) {
	f := newReplayFixture(t, LookRawCycles)
	r := f.step(t, 1)
	if r.State != ReplayLeasing || r.LeaseID == "" {
		t.Fatalf("after acquire: %s %q", r.State, r.LeaseID)
	}
	r = f.step(t, 2) // warm, then bind
	if r.State != ReplayRendering || r.ContainerID != "pod-11111111-2222-3333-4444-555555555555-cycles" {
		t.Fatalf("after bind: %s %+v", r.State, r)
	}
	if got := f.engine.workloads; len(got) != 1 || got[0] != "warm:"+CyclesWorkload {
		t.Fatalf("warm must target the cycles workload: %v", got)
	}
	r = f.step(t, 1) // job start
	if len(f.cycles.started) != 1 || f.cycles.pkgs[0] != stageCookPackageID("rev-1", "bb", "aa", "VFStageBase_v1") {
		t.Fatalf("job start: %v %v", f.cycles.started, f.cycles.pkgs)
	}
	// Rendering keeps the lease alive.
	f.clock.Advance(replayHeartbeatEvery)
	f.step(t, 1)
	if f.leases.heartbeats == 0 {
		t.Fatal("no heartbeat while rendering")
	}
	f.cycles.mu.Lock()
	f.cycles.state, f.cycles.done = "done", 3
	f.cycles.mu.Unlock()
	r = f.step(t, 1) // render done -> settling
	if r.State != ReplayRendering || !readProgress(r).Settling {
		t.Fatalf("render done must settle the lease first: %s", r.State)
	}
	r = f.step(t, 3) // reclaim, release, -> publishing
	if r.State != ReplayPublishing {
		t.Fatalf("after settle: %s %s", r.State, readProgress(r).LastError)
	}
	rel := f.leases.releases[len(f.leases.releases)-1]
	if rel.ReclaimMode != "container_exited" || rel.ContainerID != r.ContainerID || !rel.WorkerSettled {
		t.Fatalf("release must be node-verified container_exited: %+v", rel)
	}
	r = f.step(t, 1)
	if r.State != ReplayDone || r.FinishedAt == nil {
		t.Fatalf("publish: %s %s %s", r.State, r.FailureReason, readProgress(r).LastError)
	}
	var out struct {
		Outputs         []replayOutput `json:"outputs"`
		ProjectRevision string         `json:"project_revision_id"`
	}
	_ = json.Unmarshal(r.Outputs, &out)
	if !validUUID(out.ProjectRevision) || len(f.projects.commits) != 1 {
		t.Fatalf("outputs must be committed as one project revision: %q commits=%d", out.ProjectRevision, len(f.projects.commits))
	}
	for _, c := range f.projects.commits {
		ups := c["changes"].(map[string]any)["upsert_files"].([]map[string]any)
		if len(ups) != 5 || ups[0]["path"] != "replays/"+r.ReplayJobID+"/master_mp4.mp4" || ups[0]["role"] != "l2_replay" {
			t.Fatalf("commit upserts: %+v", ups)
		}
	}
	if len(out.Outputs) != 5 || out.Outputs[0].Name != "master_mp4" || out.Outputs[0].MediaType != "video/mp4" {
		t.Fatalf("outputs: %+v", out.Outputs)
	}
	view := replayView(r)
	if view["state"] != ReplayDone || view["frames_done"] != 3 {
		t.Fatalf("view: %v", view)
	}
}

func TestReplaySchedulerWaitsForTheLiveStageOnTheSameSlot(t *testing.T) {
	f := newReplayFixture(t, LookRawCycles)
	f.store.sessions["stg_live"] = StageSession{OrganizationID: f.job.OrganizationID, ProjectID: f.job.ProjectID, SessionID: "stg_live", RuntimeSlot: "world-stage-ue5", State: StageStreaming}
	r := f.step(t, 3)
	if r.State != ReplayQueued || f.leases.acquires != 0 || !replayView(r)["awaiting_l1_release"].(bool) {
		t.Fatalf("replay must not preempt L1: %s acquires=%d", r.State, f.leases.acquires)
	}
}

func TestReplaySchedulerReleasesTheLeaseBeforeFailing(t *testing.T) {
	f := newReplayFixture(t, LookRawCycles)
	f.step(t, 4) // acquire, warm, bind, start
	f.cycles.mu.Lock()
	f.cycles.state, f.cycles.errText = "failed", "blender exited with 1"
	f.cycles.mu.Unlock()
	r := f.step(t, 1)
	if r.State != ReplayRendering || !readProgress(r).Settling {
		t.Fatalf("failure must settle first: %s", r.State)
	}
	r = f.step(t, 4)
	if r.State != ReplayFailed || r.FailureReason != "CYCLES_FAILED: blender exited with 1" || len(f.leases.releases) != 1 {
		t.Fatalf("failed: %s %q releases=%d", r.State, r.FailureReason, len(f.leases.releases))
	}
	if _, err := f.store.UpdateReplay(context.Background(), r.OrganizationID, r.ProjectID, r.ReplayJobID, func(n *StageReplay) error {
		n.State = ReplayQueued
		return nil
	}); err == nil {
		t.Fatal("finished replay must be immutable")
	}
}

func TestReplaySchedulerBindDeadlineReleasesUnboundLease(t *testing.T) {
	f := newReplayFixture(t, LookRawCycles)
	f.cycles.ready = false
	f.step(t, 2) // acquire, warm
	f.clock.Advance(2 * UnboundBindDeadline)
	r := f.step(t, 1)
	if !readProgress(r).Settling || readProgress(r).PendingFailure != "UNBOUND_BIND_DEADLINE" {
		t.Fatalf("bind deadline: %+v", readProgress(r))
	}
	r = f.step(t, 4)
	if r.State != ReplayFailed || f.leases.releases[len(f.leases.releases)-1].ReclaimMode != "abort_unstarted" {
		t.Fatalf("unbound lease must be released abort_unstarted: %s %+v", r.State, f.leases.releases)
	}
}

func TestReplayCreateIsIdempotentAndNeedsASealedTake(t *testing.T) {
	f := newReplayFixture(t, LookRawCycles)
	again, created, err := f.store.CreateReplay(context.Background(), StageReplay{OrganizationID: f.job.OrganizationID, ProjectID: f.job.ProjectID, ReplayJobID: f.job.ReplayJobID,
		TakeID: "take_1", IdempotencyKey: "rp-1", RequestDigest: f.job.RequestDigest, LookReproducibility: LookRawCycles, QualityProfile: "master", Plan: f.job.Plan, RuntimeSlot: "world-stage-ue5"})
	if err != nil || created || again.ReplayJobID != f.job.ReplayJobID {
		t.Fatalf("same key must return the same job: %v %v", created, err)
	}
	if _, _, err := f.store.CreateReplay(context.Background(), StageReplay{OrganizationID: f.job.OrganizationID, ProjectID: f.job.ProjectID, ReplayJobID: "rpl_" + fmt.Sprintf("%032x", 2),
		TakeID: "take_1", IdempotencyKey: "rp-2", RequestDigest: sha256Hex([]byte("x")), LookReproducibility: LookCyclesPlusDLSS5, QualityProfile: "master", Plan: f.job.Plan, RuntimeSlot: "world-stage-ue5"}); err == nil {
		t.Fatal("a look different from the sealed take must be refused")
	}
}

func TestReplaySchedulerWaitsWhenNoCardFitsYet(t *testing.T) {
	f := newReplayFixture(t, LookRawCycles)
	f.leases.topologyFirst = 2
	r := f.step(t, 2)
	if r.State != ReplayQueued || readProgress(r).LastError != "WAITING_FOR_CARD" {
		t.Fatalf("a busy card must keep the job queued: %s %q", r.State, readProgress(r).LastError)
	}
	r = f.step(t, 1)
	if r.State != ReplayLeasing {
		t.Fatalf("job must lease once a card frees up: %s", r.State)
	}
	g := newReplayFixture(t, LookRawCycles)
	g.leases.topologyFirst = 100
	g.clock.Advance(replayCardWait + time.Minute)
	if r := g.step(t, 1); r.State != ReplayFailed {
		t.Fatalf("job must fail after waiting too long for a card: %s", r.State)
	}
}

// runUntil steps the scheduler until the job reaches one of the states (or fails the test).
func (f *replayFixture) runUntil(t *testing.T, states ...string) StageReplay {
	t.Helper()
	for i := 0; i < 20; i++ {
		r := f.step(t, 1)
		for _, st := range states {
			if r.State == st {
				return r
			}
		}
	}
	t.Fatalf("job never reached %v", states)
	return StageReplay{}
}

func TestReplaySchedulerPlusEnhancesInTheCyclesJobAndPublishesBothMasters(t *testing.T) {
	f := newReplayFixture(t, LookCyclesPlusDLSS5)
	f.runUntil(t, ReplayRendering)
	f.step(t, 1) // job start
	if len(f.cycles.tracks) != 1 || len(f.cycles.tracks[0]) != 3 || f.cycles.tracks[0][0].Passes != 2 {
		t.Fatalf("the Cycles job must carry the enhancer track: %+v", f.cycles.tracks)
	}
	f.cycles.mu.Lock()
	f.cycles.state, f.cycles.done = "done", 3
	f.cycles.mu.Unlock()
	r := f.runUntil(t, ReplayDone, ReplayFailed)
	if r.State != ReplayDone {
		t.Fatalf("plus publish: %s %s %s", r.State, r.FailureReason, readProgress(r).LastError)
	}
	for _, w := range f.engine.workloads {
		if w != "warm:"+CyclesWorkload && w != "reclaim:"+CyclesWorkload {
			t.Fatalf("plus must stay on the one Cycles workload and lease: %v", f.engine.workloads)
		}
	}
	var out struct {
		Outputs []replayOutput `json:"outputs"`
	}
	_ = json.Unmarshal(r.Outputs, &out)
	got := map[string]string{}
	for _, o := range out.Outputs {
		got[o.Name] = o.SHA256
	}
	if got["master_mp4"] != sha256Hex([]byte("mp4-plus")) || got["raw_master_mp4"] != sha256Hex([]byte("mp4-bytes")) {
		t.Fatalf("master_mp4 must be the enhanced master and raw_master_mp4 the Cycles one: %v", got)
	}
	if got["keyframe_0000"] != sha256Hex([]byte("plus-frame_0000.png")) || got["keyframe_0002"] != sha256Hex([]byte("plus-frame_0002.png")) {
		t.Fatalf("key frames must be the enhanced frames: %v", got)
	}
}

func TestReplaySchedulerNeverPublishesRawCyclesAsPlus(t *testing.T) {
	f := newReplayFixture(t, LookCyclesPlusDLSS5)
	var doc map[string]any
	_ = json.Unmarshal(f.cycles.receipt, &doc)
	delete(doc, "enhancement")
	f.cycles.receipt, _ = json.Marshal(doc)
	f.runUntil(t, ReplayRendering)
	f.step(t, 1)
	f.cycles.mu.Lock()
	f.cycles.state, f.cycles.done = "done", 3
	f.cycles.mu.Unlock()
	r := f.runUntil(t, ReplayDone, ReplayFailed)
	if r.State != ReplayFailed || r.FailureReason != "ENHANCEMENT_RECEIPT_INVALID" {
		t.Fatalf("a plus job without an enhancement record must fail: %s %s", r.State, r.FailureReason)
	}
	if f.arts.uploads != 0 {
		t.Fatalf("nothing may be published: %d uploads", f.arts.uploads)
	}
}

func TestExpandEnhancerTrackFollowsTheResampledCameraFrames(t *testing.T) {
	doc := TakeLog{StartFrame: 10, FrameCount: 3, CameraTrack: []takeCameraFrame{{FrameID: 10}, {FrameID: 12}, {FrameID: 15}},
		EnhancerTrack: []takeEnhancerEvent{
			{FrameID: 10, Enabled: true, Passes: 1, Intensity: 0.5, HistoryReset: true},
			{FrameID: 11, Enabled: true, Passes: 2, Intensity: 0.9, HistoryReset: true}, // engine frame dropped by 24 fps resampling
			{FrameID: 14, Enabled: true, Passes: 2, Intensity: 0.7},
		}}
	track, passes, err := expandEnhancerTrack(doc)
	if err != nil || passes != 2 || len(track) != 3 {
		t.Fatalf("expand: %v %d %+v", err, passes, track)
	}
	want := []struct {
		intensity float64
		reset     int
	}{{0.5, 1}, {0.9, 1}, {0.7, 0}}
	for i, w := range want {
		if track[i].FrameID != int64(i) || track[i].Intensity != w.intensity || track[i].HistoryReset != w.reset {
			t.Fatalf("entry %d: %+v want %+v", i, track[i], w)
		}
	}
	doc.CameraTrack[2].HistoryReset = true // a camera cut folded into this sample by the resampling
	track, _, _ = expandEnhancerTrack(doc)
	if track[2].HistoryReset != 1 {
		t.Fatalf("a camera cut must reset history: %+v", track[2])
	}
	doc.CameraTrack = doc.CameraTrack[:2]
	if _, _, err := expandEnhancerTrack(doc); err == nil {
		t.Fatal("a camera track shorter than frame_count must be rejected")
	}
}
