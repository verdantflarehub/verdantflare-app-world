package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// ---- clock ----

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}
}
func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// ---- project authority ----

type fakeProjects struct {
	mu       sync.Mutex
	writable map[string]bool // org/project -> write
	readable map[string]bool
	calls    int
	commits  map[string]map[string]any // commit_id -> payload
	revs     map[string]string         // commit_id -> revision id
}

func newFakeProjects() *fakeProjects {
	return &fakeProjects{writable: map[string]bool{}, readable: map[string]bool{}}
}

func (f *fakeProjects) grant(org, project string, write bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readable[org+"/"+project] = true
	if write {
		f.writable[org+"/"+project] = true
	}
}

func (f *fakeProjects) Open(_ context.Context, auth Authority, projectID, revisionID string, requireWrite bool) (ProjectOpenResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	key := auth.OrganizationID + "/" + projectID
	if !f.readable[key] {
		return ProjectOpenResponse{}, errForbidden
	}
	if requireWrite && !f.writable[key] {
		return ProjectOpenResponse{}, errForbidden
	}
	return ProjectOpenResponse{ProjectID: projectID, RevisionID: revisionID, CanWrite: f.writable[key]}, nil
}

func (f *fakeProjects) Commit(_ context.Context, auth Authority, payload map[string]any) (ProjectCommitResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	project, _ := payload["project_id"].(string)
	commitID, _ := payload["commit_id"].(string)
	if !f.writable[auth.OrganizationID+"/"+project] {
		return ProjectCommitResponse{}, errForbidden
	}
	if !validUUID(commitID) {
		return ProjectCommitResponse{}, errInvalid
	}
	if f.commits == nil {
		f.commits, f.revs = map[string]map[string]any{}, map[string]string{}
	}
	if rev, ok := f.revs[commitID]; ok { // the project service is idempotent on commit_id
		return ProjectCommitResponse{ProjectID: project, RevisionID: rev}, nil
	}
	f.commits[commitID] = payload
	f.revs[commitID] = uuid.NewString()
	return ProjectCommitResponse{ProjectID: project, RevisionID: f.revs[commitID]}, nil
}

// ---- set package ----

func makeGLB(t testing.TB, materials ...string) []byte {
	t.Helper()
	mats := make([]map[string]string, 0, len(materials))
	for _, m := range materials {
		mats = append(mats, map[string]string{"name": m})
	}
	js, _ := json.Marshal(map[string]any{"asset": map[string]string{"version": "2.0"}, "materials": mats})
	for len(js)%4 != 0 {
		js = append(js, ' ')
	}
	bin := []byte{0, 0, 0, 0}
	total := 12 + 8 + len(js) + 8 + len(bin)
	var buf bytes.Buffer
	buf.WriteString("glTF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(2))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(total))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(js)))
	buf.WriteString("JSON")
	buf.Write(js)
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(bin)))
	buf.WriteString("BIN\x00")
	buf.Write(bin)
	return buf.Bytes()
}

func hexSHA(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func validRigDoc(glb []byte) map[string]any {
	return map[string]any{
		"schema_version": "stage-rig/v1",
		"backdrop": map[string]any{
			"scene_glb": map[string]any{"path": "backdrop/scene.glb", "sha256": hexSHA(glb)},
		},
		"color_pipeline": map[string]any{"working_space": "Rec.709", "view_transform": "AgX_Base_sRGB", "manual_ev100": 9.5},
		"lights": []any{
			map[string]any{"light_id": "sun", "kind": "directional", "position_m": []any{0, 10, 0}, "rotation_xyzw": []any{0, 0, 0, 1}, "illuminance_lux": 20000, "kelvin": 5600, "tint_rgb": []any{1, 1, 1}, "cast_shadows": true, "volumetric_scattering_intensity": 1},
			map[string]any{"light_id": "top", "kind": "point", "position_m": []any{0, 3, 0}, "rotation_xyzw": []any{0, 0, 0, 1}, "luminous_intensity_cd": 800, "kelvin": 3200, "tint_rgb": []any{1, 0.9, 0.8}, "cast_shadows": true, "volumetric_scattering_intensity": 0},
			map[string]any{"light_id": "lamp1", "kind": "spot", "position_m": []any{1, 2.5, -2}, "rotation_xyzw": []any{0, 0, 0, 1}, "luminous_flux_lm": 1200, "kelvin": 2700, "tint_rgb": []any{1, 0.8, 0.6}, "cast_shadows": false, "volumetric_scattering_intensity": 0, "fixture_node_name": "Lamp_01", "enabled": false},
		},
		"cameras": []any{
			map[string]any{"camera_id": "cam_a", "position_m": []any{0, 1.6, 5}, "rotation_xyzw": []any{0, 0, 0, 1}, "sensor_width_mm": 36, "sensor_height_mm": 20.25, "focal_length_mm": 35, "sensor_fit": "HORIZONTAL", "clip_near_m": 0.1, "clip_far_m": 1000},
			map[string]any{"camera_id": "cam_b", "position_m": []any{3, 1.6, 2}, "rotation_xyzw": []any{0, 0.7071068, 0, 0.7071068}, "sensor_width_mm": 36, "sensor_height_mm": 20.25, "focal_length_mm": 50, "sensor_fit": "HORIZONTAL", "clip_near_m": 0.1, "clip_far_m": 1000},
		},
		"material_overrides": []any{
			map[string]any{"material_name": "WetAsphalt", "material_role": "wet_clearcoat_normal"},
			map[string]any{"material_name": "MudDecal", "material_role": "dithered_decal_blend"},
		},
	}
}

func packageFor(t testing.TB, rig map[string]any, glb []byte) MapPackageSource {
	t.Helper()
	raw, err := json.Marshal(rig)
	if err != nil {
		t.Fatal(err)
	}
	return MapPackageSource{Files: map[string][]byte{"rig/stage_rig.json": raw, "backdrop/scene.glb": glb}, Symlinks: map[string]bool{}}
}

type fakePackages struct {
	mu  sync.Mutex
	src map[string]StagePackageSource // revision -> package
}

func (f *fakePackages) Load(_ context.Context, _ Authority, _ string, rev string) (StagePackageSource, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	src, ok := f.src[rev]
	if !ok {
		return nil, "", errNotFound
	}
	return src, "rig/stage_rig.json", nil
}

// ---- :5056 scheduler simulator (via the control proxy contract) ----

type fakeLease struct {
	dec       StageLeaseDecision
	keys      map[string]string // idempotency key -> body digest
	bound     bool
	grantedAt time.Time
}

type fakeScheduler struct {
	lastCandidates []string
	mu             sync.Mutex
	clock          *fakeClock
	leases         map[string]*fakeLease
	acquireByKey   map[string]string
	queueFirst     int // number of acquires that return 202 queued first
	topologyFirst  int // number of acquires rejected with TOPOLOGY_UNSATISFIABLE first
	gpus           []string
	acquires       int
	warmsBlocked   bool
	conflictOnce   map[string]bool // action -> inject one version conflict
	releaseErr     error
	releases       []StageReleaseRequest
	heartbeats     int
	binds          []StageBindRequest
	nodeVerifyBad  bool
}

func newFakeScheduler(clock *fakeClock) *fakeScheduler {
	return &fakeScheduler{clock: clock, leases: map[string]*fakeLease{}, acquireByKey: map[string]string{}, gpus: []string{"GPU-29a56c24-484e-d51d-fac9-b141be9e24c5"}, conflictOnce: map[string]bool{}}
}

func digestOf(v any) string { raw, _ := json.Marshal(v); return hexSHA(raw) }

func (f *fakeScheduler) Acquire(_ context.Context, req StageAcquireRequest) (StageLeaseDecision, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// Station :5056 only knows these priority classes; anything else is a 400.
	if req.PriorityClass != "human_wake" && req.PriorityClass != "shared_slice" && req.PriorityClass != "exclusive_batch" {
		return StageLeaseDecision{}, 400, fmt.Errorf("%w: invalid priority_class %q", errDependency, req.PriorityClass)
	}
	if id, ok := f.acquireByKey[req.IdempotencyKey]; ok {
		l := f.leases[id]
		if l.keys[req.IdempotencyKey] != digestOf(req) {
			return StageLeaseDecision{}, 409, errLeaseIdemConflict
		}
		return l.dec, statusFor(l.dec), nil
	}
	f.lastCandidates = append([]string{}, req.CandidateGPUUUIDs...)
	f.acquires++
	id := uuid.NewString()
	l := &fakeLease{keys: map[string]string{req.IdempotencyKey: digestOf(req)}}
	l.dec = StageLeaseDecision{LeaseID: id, HolderAppID: "world-stage-ue5", NodeUID: "node-1", Version: 1, GPUUUIDs: []string{}}
	if f.topologyFirst > 0 {
		f.topologyFirst--
		delete(f.acquireByKey, req.IdempotencyKey)
		return StageLeaseDecision{}, 409, errLeaseTopology
	}
	if f.queueFirst > 0 {
		f.queueFirst--
		l.dec.State = "queued"
	} else {
		f.grant(l)
	}
	f.leases[id] = l
	f.acquireByKey[req.IdempotencyKey] = id
	return l.dec, statusFor(l.dec), nil
}

func (f *fakeScheduler) grant(l *fakeLease) {
	l.dec.State = "leased"
	l.dec.FencingToken = 14993 + int64(len(f.leases))
	l.dec.GPUUUIDs = append([]string(nil), f.gpus...)
	l.dec.GPUUUID = f.gpus[0]
	l.dec.ExpiresAt = f.clock.Now().Add(90 * time.Second).Format(time.RFC3339Nano)
	l.dec.Version++
	l.grantedAt = f.clock.Now()
}

func (f *fakeScheduler) grantQueued() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, l := range f.leases {
		if l.dec.State == "queued" {
			f.grant(l)
		}
	}
}

func statusFor(d StageLeaseDecision) int {
	if d.State == "queued" || d.State == "draining" {
		return 202
	}
	return 200
}

func (f *fakeScheduler) Get(_ context.Context, id string) (StageLeaseDecision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l, ok := f.leases[id]
	if !ok {
		return StageLeaseDecision{}, errLeaseNotFound
	}
	return l.dec, nil
}

func (f *fakeScheduler) check(l *fakeLease, action, key string, body any, fence, version int64) (bool, error) {
	if prev, ok := l.keys[key]; ok {
		if prev != digestOf(body) {
			return false, errLeaseIdemConflict
		}
		return true, nil
	}
	if f.conflictOnce[action] {
		f.conflictOnce[action] = false
		l.dec.Version++ // someone else advanced the lease
		return false, errLeaseVersionConflict
	}
	if l.dec.State == "released" || l.dec.State == "expired" {
		return false, errLeaseNotActive
	}
	if fence != l.dec.FencingToken {
		return false, errLeaseFencingRevoked
	}
	if version != l.dec.Version {
		return false, errLeaseVersionConflict
	}
	return false, nil
}

func (f *fakeScheduler) BindTarget(_ context.Context, id string, req StageBindRequest) (StageLeaseDecision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l, ok := f.leases[id]
	if !ok {
		return StageLeaseDecision{}, errLeaseNotFound
	}
	replay, err := f.check(l, "bind", req.IdempotencyKey, req, req.FencingToken, req.ExpectedVersion)
	if err != nil || replay {
		return l.dec, err
	}
	if f.clock.Now().Sub(l.grantedAt) > 60*time.Second {
		l.dec.State = "expired"
		return l.dec, errLeaseNotActive
	}
	if len(req.ActualGPUUUIDs) == 0 {
		return l.dec, errLeaseTopology
	}
	for _, actual := range req.ActualGPUUUIDs {
		if !containsString(f.gpus, actual) {
			return l.dec, errLeaseTopology
		}
	}
	l.keys[req.IdempotencyKey] = digestOf(req)
	f.binds = append(f.binds, req)
	l.bound = true
	if !sameGPUSet(l.dec.GPUUUIDs, req.ActualGPUUUIDs) {
		l.dec.FencingToken++
	}
	l.dec.State = "running"
	if !sameGPUSet(l.dec.GPUUUIDs, req.ActualGPUUUIDs) {
		l.dec.FencingToken++
	}
	l.dec.GPUUUIDs = append([]string(nil), req.ActualGPUUUIDs...)
	l.dec.GPUUUID = req.ActualGPUUUIDs[0]
	l.dec.PodUID, l.dec.ContainerID, l.dec.BootID = req.PodUID, req.ContainerID, req.BootID
	l.dec.Version++
	return l.dec, nil
}

func (f *fakeScheduler) Heartbeat(_ context.Context, id string, req StageHeartbeatRequest) (StageLeaseDecision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l, ok := f.leases[id]
	if !ok {
		return StageLeaseDecision{}, errLeaseNotFound
	}
	replay, err := f.check(l, "heartbeat", req.IdempotencyKey, req, req.FencingToken, req.ExpectedVersion)
	if err != nil || replay {
		return l.dec, err
	}
	l.keys[req.IdempotencyKey] = digestOf(req)
	f.heartbeats++
	l.dec.Version++
	l.dec.ExpiresAt = f.clock.Now().Add(90 * time.Second).Format(time.RFC3339Nano)
	return l.dec, nil
}

func (f *fakeScheduler) Release(_ context.Context, id string, req StageReleaseRequest) (StageLeaseDecision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l, ok := f.leases[id]
	if !ok {
		return StageLeaseDecision{}, errLeaseNotFound
	}
	if f.releaseErr != nil {
		return StageLeaseDecision{}, f.releaseErr
	}
	if l.dec.State == "released" || l.dec.State == "expired" {
		return l.dec, nil
	}
	replay, err := f.check(l, "release", req.IdempotencyKey, req, req.FencingToken, req.ExpectedVersion)
	if err != nil || replay {
		return l.dec, err
	}
	if len(l.dec.GPUUUIDs) > 0 && !req.WorkerSettled {
		return StageLeaseDecision{}, errLeaseWorkerUnsettled
	}
	if f.nodeVerifyBad {
		return StageLeaseDecision{}, errLeaseQuarantined
	}
	l.keys[req.IdempotencyKey] = digestOf(req)
	f.releases = append(f.releases, req)
	l.dec.State = "released"
	l.dec.Version++
	return l.dec, nil
}

func (f *fakeScheduler) expire(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.leases[id].dec.State = "expired"
	f.leases[id].dec.Version++
}

// ---- operator-engine ----

type fakeEngine struct {
	mu        sync.Mutex
	sched     *fakeScheduler
	desired   int32
	ready     int32
	warms     []string
	reclaims  []string
	podLinger bool
}

func (e *fakeEngine) Warm(_ context.Context, leaseID string) error {
	e.sched.mu.Lock()
	l, ok := e.sched.leases[leaseID]
	granted := ok && l.dec.Granted() && l.dec.HolderAppID == "world-stage-ue5"
	e.sched.mu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()
	if !granted {
		return fmt.Errorf("%w: warm returned HTTP 409 LEASE_REQUIRED", errDependency)
	}
	e.warms = append(e.warms, leaseID)
	e.desired, e.ready = 1, 1
	return nil
}

func (e *fakeEngine) Reclaim(_ context.Context, leaseID string) (StageReclaimResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.reclaims = append(e.reclaims, leaseID)
	e.desired = 0
	if !e.podLinger {
		e.ready = 0
	}
	return StageReclaimResult{AppID: "world-stage-ue5", ScaledToZero: true, WorkerSettled: e.ready == 0}, nil
}

func (e *fakeEngine) Status(context.Context) (StageEngineStatus, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return StageEngineStatus{AppID: "world-stage-ue5", Deployment: "world-stage-ue5", DesiredReplicas: e.desired, ReadyReplicas: e.ready}, nil
}

// ---- in-Pod runtime ----

type fakeRuntime struct {
	mu         sync.Mutex
	identity   StageRuntimeIdentity
	identErr   error
	events     []StageRuntimeEvent
	eventsErr  error
	applied    []StageRuntimeCommand
	applyErr   error
	frame      int64
	seen       map[string]StageAppliedReceipt
	splits     []float64
	samplesErr error
	badReceipt bool
	seats      []string
	seatErr    error
	// shown reports light cues as first visible on a frame (runtime light_applied).
	shown map[int64][]StageLightApplied
}

func newFakeRuntime(gpus []string) *fakeRuntime {
	r := &fakeRuntime{frame: 100, seen: map[string]StageAppliedReceipt{}}
	r.identity = StageRuntimeIdentity{ProtocolVersion: StageRuntimeProtocol, Ready: true, NodeUID: "node-1", PodUID: "pod-uid-1", ContainerID: "containerd://abc", BootID: "boot-1", GPUUUIDs: gpus, ImageDigest: "sha256:" + strings.Repeat("1", 64), CookManifestSHA256: strings.Repeat("c", 64)}
	r.identity.Enhancer.Available = true
	r.identity.Enhancer.SupportedTransports = []string{"e0", "e1", "e2"}
	r.identity.Enhancer.ActiveTransport = "e1"
	r.identity.Enhancer.RuntimeVersion = StageNGXRuntime
	r.identity.Enhancer.Preset = StagePreset
	return r
}

func (r *fakeRuntime) Start(context.Context, StageSession, string) error { return nil }

func (r *fakeRuntime) Identity(context.Context) (StageRuntimeIdentity, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.identity, r.identErr
}

func (r *fakeRuntime) Events(_ context.Context, after int64) ([]StageRuntimeEvent, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.eventsErr != nil {
		return nil, r.eventsErr
	}
	out := []StageRuntimeEvent{}
	for _, e := range r.events {
		if e.Seq > after {
			out = append(out, e)
		}
	}
	return out, nil
}

func (r *fakeRuntime) push(ev StageRuntimeEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ev.Seq = int64(len(r.events) + 1)
	r.events = append(r.events, ev)
}

func (r *fakeRuntime) Telemetry(context.Context) (StageTelemetry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return StageTelemetry{Window: 240, FPS: 55, P50MS: 17, P99MS: 19, UEGPUMS: 9.9, EnhancerGPUMS: 3.05, BusWaitMS: 1.25, EncodeMS: 2, LastFrameID: r.frame}, nil
}

func (r *fakeRuntime) Apply(_ context.Context, cmd StageRuntimeCommand) (StageAppliedReceipt, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.applyErr != nil {
		return StageAppliedReceipt{}, r.applyErr
	}
	key := fmt.Sprintf("%d/%d", cmd.SessionGeneration, cmd.CommandSeq)
	if rc, ok := r.seen[key]; ok { // runtime-side dedupe
		rc.Duplicate = true
		return rc, nil
	}
	if _, err := buildUECommand(cmd); err != nil {
		return StageAppliedReceipt{}, err
	}
	r.frame += 3
	rc := StageAppliedReceipt{AppliedFrameID: r.frame, CommandSeq: cmd.CommandSeq, SessionGeneration: cmd.SessionGeneration}
	if r.badReceipt {
		rc.CommandSeq += 7
	}
	r.seen[key] = rc
	r.applied = append(r.applied, cmd)
	return rc, nil
}

func (r *fakeRuntime) CameraSamples(_ context.Context, _ int64, start, end int64) ([]StageCameraSample, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.samplesErr != nil {
		return nil, r.samplesErr
	}
	out := []StageCameraSample{}
	for f := start; f <= end; f++ {
		x := float64(f-start) * 0.02
		out = append(out, StageCameraSample{FrameID: f, TimestampUS: 1_000_000 + (f-start)*41_667, PositionM: [3]float64{x, 1.6, 5 - x}, RotationXYZW: directionQuat(float64(f-start)*0.5, -2),
			SensorWidthMM: 36, SensorHeightMM: 20.25, FocalLengthMM: 35, ClipNearM: 0.1, ClipFarM: 1000, LightsApplied: r.shown[f]})
	}
	return out, nil
}

func (r *fakeRuntime) TransferSeat(_ context.Context, sessionID, toUserID string, seatGeneration int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seatErr != nil {
		return r.seatErr
	}
	r.seats = append(r.seats, fmt.Sprintf("%s/%s/%d", sessionID, toUserID, seatGeneration))
	return nil
}

func (r *fakeRuntime) SetSplitX(_ context.Context, _, _, _ int64, x float64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.splits = append(r.splits, x)
	return nil
}

// ---- artifact ----

type fakeArtifacts struct {
	strictPrincipal bool
	mu              sync.Mutex
	byWrite         map[string]ArtifactUploadReceipt
	content         map[string][]byte
	uploads         int
	failNext        int
	tamper          bool
	downloads       int
}

func newFakeArtifacts() *fakeArtifacts {
	return &fakeArtifacts{byWrite: map[string]ArtifactUploadReceipt{}, content: map[string][]byte{}}
}

func (a *fakeArtifacts) GetMetadata(_ context.Context, _ Authority, ref ContentRef, _, _ string) (ArtifactMetadata, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	b, ok := a.content[ref.VersionID]
	if !ok {
		return ArtifactMetadata{}, errNotFound
	}
	return ArtifactMetadata{StoreID: ref.StoreID, ArtifactID: ref.ArtifactID, VersionID: ref.VersionID, Size: int64(len(b)), SHA256: hexSHA(b)}, nil
}

func (a *fakeArtifacts) DownloadContent(_ context.Context, _ Authority, ref ContentRef, projectID, revisionID string, w io.Writer, max int64) (int64, error) {
	// Station Artifact accepts a project scope only as a (project_id, project_revision_id) pair:
	// half a pair is a 400 there, which the client maps to errInvalid.
	if (projectID == "") != (revisionID == "") {
		return 0, errInvalid
	}
	a.mu.Lock()
	b, ok := a.content[ref.VersionID]
	a.downloads++
	a.mu.Unlock()
	if !ok {
		return 0, errNotFound
	}
	if int64(len(b)) > max {
		return 0, errInvalid
	}
	n, err := w.Write(b)
	return int64(n), err
}

func (a *fakeArtifacts) UploadImmutable(_ context.Context, auth Authority, writeID, projectID, _ string, data []byte) (ArtifactUploadReceipt, error) {
	// Station Artifact rejects a principal whose ids are not UUIDs (403); opt-in for fixtures with UUID identities.
	if a.strictPrincipal && (!validUUID(auth.UserID) || !validUUID(auth.OrganizationID) || !validUUID(auth.RequestID)) {
		return ArtifactUploadReceipt{}, errForbidden
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !validUUID(writeID) || !validUUID(projectID) {
		return ArtifactUploadReceipt{}, errInvalid
	}
	if a.failNext > 0 {
		a.failNext--
		// The bytes land but the response is lost.
		rc := a.store(writeID, data)
		_ = rc
		return ArtifactUploadReceipt{}, errDependency
	}
	return a.store(writeID, data), nil
}

func (a *fakeArtifacts) store(writeID string, data []byte) ArtifactUploadReceipt {
	if rc, ok := a.byWrite[writeID]; ok {
		return rc
	}
	a.uploads++
	rc := ArtifactUploadReceipt{UploadID: uuid.NewString(), StoreID: uuid.NewString(), ArtifactID: uuid.NewString(), VersionID: uuid.NewString(), SizeBytes: int64(len(data)), SHA256: hexSHA(data)}
	stored := append([]byte(nil), data...)
	if a.tamper {
		stored = append(stored, ' ')
	}
	a.content[rc.VersionID] = stored
	a.byWrite[writeID] = rc
	return rc
}

// ---- harness ----

type stageHarness struct {
	t        testing.TB
	clock    *fakeClock
	store    StageStore
	projects *fakeProjects
	packages *fakePackages
	sched    *fakeScheduler
	engine   *fakeEngine
	runtime  *fakeRuntime
	arts     *fakeArtifacts
	cp       *StageControlPlane
	auth     Authority
	org      string
	project  string
	rev      string
}

func newStageHarness(t testing.TB) *stageHarness {
	t.Helper()
	clock := newFakeClock()
	h := &stageHarness{t: t, clock: clock, projects: newFakeProjects(), sched: newFakeScheduler(clock), arts: newFakeArtifacts(), org: "org-a", project: uuid.NewString(), rev: "rev-1"}
	mem := NewMemoryStageStore()
	mem.now = clock.Now
	h.store = mem
	h.engine = &fakeEngine{sched: h.sched}
	h.runtime = newFakeRuntime(h.sched.gpus)
	glb := makeGLB(t, "WetAsphalt", "MudDecal", "Glass")
	h.packages = &fakePackages{src: map[string]StagePackageSource{h.rev: packageFor(t, validRigDoc(glb), glb)}}
	h.projects.grant(h.org, h.project, true)
	h.auth = Authority{UserID: "director-1", OrganizationID: h.org, RequestID: "req-1"}
	h.cp = h.newControlPlane()
	return h
}

func (h *stageHarness) newControlPlane() *StageControlPlane {
	return &StageControlPlane{Store: h.store, Projects: h.projects, Artifacts: h.arts, Packages: h.packages, Leases: h.sched, Engine: h.engine, Runtime: h.runtime, Now: h.clock.Now, BasePackage: "VFStageBase_v1", LeaseTTLSeconds: 90}
}

func (h *stageHarness) open(key string) StageSession {
	h.t.Helper()
	res, err := h.cp.Open(context.Background(), h.auth, StageOpenRequest{ProjectID: h.project, SetRevisionID: h.rev, IdempotencyKey: key})
	if err != nil {
		h.t.Fatal("open:", err)
	}
	return res.Session
}

// stepUntil steps the session until pred holds or the budget is exhausted.
func (h *stageHarness) stepUntil(id string, budget int, pred func(StageSession) bool) StageSession {
	h.t.Helper()
	for i := 0; i < budget; i++ {
		s, err := h.store.LoadSession(context.Background(), id)
		if err != nil {
			h.t.Fatal(err)
		}
		if pred(s) {
			return s
		}
		if err := h.cp.Step(context.Background(), id); err != nil {
			h.t.Fatalf("step %d (%s): %v", i, s.State, err)
		}
	}
	s, _ := h.store.LoadSession(context.Background(), id)
	if !pred(s) {
		h.t.Fatalf("condition not reached; state=%s reason=%s failure=%s reclaim=%+v", s.State, s.SealingReason, s.FailureReason, s.Control.Reclaim)
	}
	return s
}

func (h *stageHarness) streaming(key string) StageSession {
	h.t.Helper()
	s := h.open(key)
	return h.stepUntil(s.SessionID, 10, func(s StageSession) bool { return s.State == StageStreaming })
}

func stateIs(state string) func(StageSession) bool {
	return func(s StageSession) bool { return s.State == state }
}

func errCode(err error) string {
	if se := asStageError(err); se != nil {
		return se.Code
	}
	return ""
}
