package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// L2 replay execution (design 6.2, T3.6). One job at a time per runtime slot:
//
//	queued -> leasing (acquire :5056, warm workload=world-stage-cycles, bind)
//	       -> rendering (Blender Cycles job; heartbeats; then reclaim + release)
//	       -> publishing (master.mp4, first/mid/last frames and receipt into the project)
//	       -> done
//
// Any failure while a lease is held first settles the lease (reclaim, then a
// node-verified container_exited release) and only then marks the job failed.
const (
	CyclesWorkload        = "world-stage-cycles"
	CyclesProtocol        = "stage-cycles/v1"
	replayHeartbeatEvery  = 30 * time.Second
	replayCardWait        = 30 * time.Minute
	replayMaxMasterBytes  = 18 << 20
	replayMaxFrameBytes   = 32 << 20
	replayMaxReceiptBytes = 4 << 20
)

// StageWorkloadEngine warms and reclaims a named inference workload through
// world-stage-ue5-control (operator-engine ?workload=...).
type StageWorkloadEngine interface {
	WarmWorkload(ctx context.Context, leaseID, workload string) error
	ReclaimWorkload(ctx context.Context, leaseID, workload string) (StageReclaimResult, error)
}

func (c *HTTPStageControlClient) WarmWorkload(ctx context.Context, leaseID, workload string) error {
	status, raw, err := c.do(ctx, http.MethodPost, "/api/v1/engine/warm?workload="+url.QueryEscape(workload), map[string]string{"leaseId": leaseID})
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("%w: warm %s returned HTTP %d %s", errDependency, workload, status, strings.TrimSpace(string(raw)))
	}
	return nil
}

func (c *HTTPStageControlClient) ReclaimWorkload(ctx context.Context, leaseID, workload string) (StageReclaimResult, error) {
	status, raw, err := c.do(ctx, http.MethodPost, "/api/v1/engine/reclaim?workload="+url.QueryEscape(workload), map[string]string{"leaseId": leaseID})
	if err != nil {
		return StageReclaimResult{}, err
	}
	if status != http.StatusOK {
		return StageReclaimResult{}, fmt.Errorf("%w: reclaim %s returned HTTP %d", errDependency, workload, status)
	}
	var out StageReclaimResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return StageReclaimResult{}, fmt.Errorf("%w: malformed reclaim result", errDependency)
	}
	return out, nil
}

// CyclesIdentity is the world-stage-cycles Pod identity for bind-target.
type CyclesIdentity struct {
	ProtocolVersion string   `json:"protocol_version"`
	Ready           bool     `json:"ready"`
	NodeUID         string   `json:"node_uid"`
	PodUID          string   `json:"pod_uid"`
	ContainerID     string   `json:"container_id"`
	BootID          string   `json:"boot_id"`
	GPUUUIDs        []string `json:"gpu_uuids"`
}

// CyclesJob is the render job view.
type CyclesJob struct {
	JobID      string          `json:"job_id"`
	State      string          `json:"state"`
	FramesDone int             `json:"frames_done"`
	FrameCount int             `json:"frame_count"`
	Error      string          `json:"error"`
	Code       string          `json:"code"`
	Receipt    json.RawMessage `json:"receipt"`
}

// StageCyclesClient drives the leased render worker.
type StageCyclesClient interface {
	Identity(ctx context.Context) (CyclesIdentity, error)
	// track is the per-frame enhancer track for l2_cycles_plus_dlss5 (nil for raw Cycles).
	StartJob(ctx context.Context, jobID, pkgID string, take json.RawMessage, look string, samples int, track []dlss5TrackEntry) (CyclesJob, error)
	Job(ctx context.Context, jobID string) (CyclesJob, error)
}

// StageReplayFiles reads job outputs from the shared workspace via the replay coordinator.
type StageReplayFiles interface {
	Fetch(ctx context.Context, jobID, rel string, maxBytes int64) ([]byte, error)
}

type stageReplayHTTP struct {
	base   string
	token  string
	client *http.Client
}

func newStageReplayHTTP(base, token, caFile string, timeout time.Duration) (*stageReplayHTTP, error) {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return nil, nil
	}
	client, err := newHTTPClientWithCA(caFile, timeout)
	if err != nil {
		return nil, err
	}
	return &stageReplayHTTP{base: base, token: strings.TrimSpace(token), client: client}, nil
}

func (h *stageReplayHTTP) call(ctx context.Context, method, path string, body any, max int64) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, h.base+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if h.token != "" {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%w: %v", errDependency, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("%w: %v", errDependency, err)
	}
	if int64(len(raw)) > max {
		return resp.StatusCode, nil, fmt.Errorf("%w: response exceeds %d bytes", errInvalid, max)
	}
	return resp.StatusCode, raw, nil
}

// HTTPCyclesClient talks to the world-stage-cycles Service.
type HTTPCyclesClient struct{ h *stageReplayHTTP }

func NewHTTPCyclesClient(base, token, caFile string) (*HTTPCyclesClient, error) {
	h, err := newStageReplayHTTP(base, token, caFile, 30*time.Second)
	if err != nil || h == nil {
		return nil, err
	}
	return &HTTPCyclesClient{h: h}, nil
}

func (c *HTTPCyclesClient) Identity(ctx context.Context) (CyclesIdentity, error) {
	status, raw, err := c.h.call(ctx, http.MethodGet, "/internal/v1/stage/identity", nil, 1<<20)
	if err != nil {
		return CyclesIdentity{}, err
	}
	if status != http.StatusOK {
		return CyclesIdentity{}, fmt.Errorf("%w: cycles identity HTTP %d", errDependency, status)
	}
	var out CyclesIdentity
	return out, json.Unmarshal(raw, &out)
}

func (c *HTTPCyclesClient) StartJob(ctx context.Context, jobID, pkgID string, take json.RawMessage, look string, samples int, track []dlss5TrackEntry) (CyclesJob, error) {
	body := map[string]any{"job_id": jobID, "pkg_id": pkgID, "take_log": take, "look": look, "samples": samples}
	if track != nil {
		body["enhancer_track"] = track
	}
	status, raw, err := c.h.call(ctx, http.MethodPost, "/internal/v1/cycles/jobs", body, 8<<20)
	if err != nil {
		return CyclesJob{}, err
	}
	var out CyclesJob
	_ = json.Unmarshal(raw, &out)
	if status != http.StatusOK && status != http.StatusAccepted {
		return out, fmt.Errorf("%w: cycles job start HTTP %d %s", errInvalid, status, out.Code)
	}
	return out, nil
}

func (c *HTTPCyclesClient) Job(ctx context.Context, jobID string) (CyclesJob, error) {
	status, raw, err := c.h.call(ctx, http.MethodGet, "/internal/v1/cycles/jobs/"+url.PathEscape(jobID), nil, 8<<20)
	if err != nil {
		return CyclesJob{}, err
	}
	if status != http.StatusOK {
		return CyclesJob{}, fmt.Errorf("%w: cycles job HTTP %d", errDependency, status)
	}
	var out CyclesJob
	return out, json.Unmarshal(raw, &out)
}

// HTTPReplayFiles reads job outputs through the replay coordinator.
type HTTPReplayFiles struct{ h *stageReplayHTTP }

func NewHTTPReplayFiles(base, token, caFile string) (*HTTPReplayFiles, error) {
	h, err := newStageReplayHTTP(base, token, caFile, 2*time.Minute)
	if err != nil || h == nil {
		return nil, err
	}
	return &HTTPReplayFiles{h: h}, nil
}

func (f *HTTPReplayFiles) Fetch(ctx context.Context, jobID, rel string, maxBytes int64) ([]byte, error) {
	status, raw, err := f.h.call(ctx, http.MethodGet, "/internal/v1/world/stage-replay/jobs/"+url.PathEscape(jobID)+"/files?path="+url.QueryEscape(rel), nil, maxBytes)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("%w: replay file %s HTTP %d", errDependency, rel, status)
	}
	return raw, nil
}

// replayProgress is the scheduler's persisted working state (column progress).
type replayProgress struct {
	RunNonce         string            `json:"run_nonce,omitempty"`
	LeaseState       string            `json:"lease_state,omitempty"`
	LeaseVersion     int64             `json:"lease_version,omitempty"`
	GPUUUIDs         []string          `json:"gpu_uuids,omitempty"`
	NodeUID          string            `json:"node_uid,omitempty"`
	GrantedAt        *time.Time        `json:"granted_at,omitempty"`
	Warmed           bool              `json:"warmed,omitempty"`
	BoundAt          *time.Time        `json:"bound_at,omitempty"`
	JobStarted       bool              `json:"job_started,omitempty"`
	FramesDone       int               `json:"frames_done"`
	FrameCount       int               `json:"frame_count"`
	LastHeartbeatAt  *time.Time        `json:"last_heartbeat_at,omitempty"`
	Settling         bool              `json:"settling,omitempty"`
	ScaledToZero     bool              `json:"scaled_to_zero,omitempty"`
	LeaseReleased    bool              `json:"lease_released,omitempty"`
	ReleaseMode      string            `json:"release_mode,omitempty"`
	PendingFailure   string            `json:"pending_failure,omitempty"`
	RenderReceipt    json.RawMessage   `json:"render_receipt,omitempty"`
	WriteIDs         map[string]string `json:"write_ids,omitempty"`
	CommitID         string            `json:"commit_id,omitempty"`
	LastError        string            `json:"last_error,omitempty"`
	AwaitingL1Since  *time.Time        `json:"awaiting_l1_since,omitempty"`
	RenderStartedAt  *time.Time        `json:"render_started_at,omitempty"`
	RenderFinishedAt *time.Time        `json:"render_finished_at,omitempty"`
}

func readProgress(r StageReplay) replayProgress {
	var p replayProgress
	_ = json.Unmarshal(r.Progress, &p)
	return p
}

func writeProgress(r *StageReplay, p replayProgress) {
	raw, _ := json.Marshal(p)
	r.Progress = raw
}

// ReplayScheduler executes persisted L2 replay jobs.
type ReplayScheduler struct {
	Store         StageReplayStore
	Takes         StageStore
	Leases        StageLeaseClient
	Engine        StageWorkloadEngine
	Cycles        StageCyclesClient
	Files         StageReplayFiles
	Artifacts     ArtifactUploader
	Projects      ProjectClient
	BasePackage   string
	PeakBudgetMiB int64
	LeaseTTL      int64
	BindDeadline  time.Duration
	Now           func() time.Time
	Log           *slog.Logger
}

// ArtifactUploader is the subset of the Artifact client used for publishing.
type ArtifactUploader interface {
	UploadImmutable(ctx context.Context, auth Authority, writeID, projectID, mediaType string, data []byte) (ArtifactUploadReceipt, error)
}

func (s *ReplayScheduler) now() time.Time { return stageNow(s.Now) }

// Run steps the scheduler until ctx ends.
func (s *ReplayScheduler) Run(ctx context.Context, tick time.Duration) {
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		if err := s.Step(ctx); err != nil && s.Log != nil {
			s.Log.Warn("stage replay step", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Step advances the oldest active job by one transition.
func (s *ReplayScheduler) Step(ctx context.Context) error {
	jobs, err := s.Store.ListActiveReplays(ctx)
	if err != nil || len(jobs) == 0 {
		return err
	}
	r := jobs[0]
	switch r.State {
	case ReplayQueued:
		return s.stepQueued(ctx, r)
	case ReplayLeasing:
		return s.stepLeasing(ctx, r)
	case ReplayRendering:
		return s.stepRendering(ctx, r)
	case ReplayPublishing:
		return s.stepPublishing(ctx, r)
	case ReplayEnhancing:
		// Legacy two-lease phase: no longer entered since A19 (enhancement runs in the Cycles job).
		return s.fail(ctx, r, "ENHANCER_PHASE_NOT_DEPLOYED")
	}
	return nil
}

func (s *ReplayScheduler) update(ctx context.Context, r StageReplay, fn func(*StageReplay, *replayProgress)) (StageReplay, error) {
	return s.Store.UpdateReplay(ctx, r.OrganizationID, r.ProjectID, r.ReplayJobID, func(n *StageReplay) error {
		p := readProgress(*n)
		fn(n, &p)
		writeProgress(n, p)
		return nil
	})
}

func (s *ReplayScheduler) note(ctx context.Context, r StageReplay, msg string) error {
	_, err := s.update(ctx, r, func(_ *StageReplay, p *replayProgress) { p.LastError = msg })
	return err
}

// fail is only used while no lease is held (or after it settled).
func (s *ReplayScheduler) fail(ctx context.Context, r StageReplay, reason string) error {
	_, err := s.update(ctx, r, func(n *StageReplay, p *replayProgress) {
		n.State, n.FailureReason = ReplayFailed, reason
	})
	return err
}

// failSettling records the failure and drives lease settlement before failing.
func (s *ReplayScheduler) failSettling(ctx context.Context, r StageReplay, reason string) error {
	_, err := s.update(ctx, r, func(_ *StageReplay, p *replayProgress) {
		if p.PendingFailure == "" {
			p.PendingFailure = reason
		}
		p.Settling = true
	})
	return err
}

func (s *ReplayScheduler) plan(r StageReplay) (StageReplayPlan, error) {
	var plan StageReplayPlan
	err := json.Unmarshal(r.Plan, &plan)
	return plan, err
}

func (s *ReplayScheduler) stepQueued(ctx context.Context, r StageReplay) error {
	// Never preempt the live stage on the same slot (sealing included).
	active, err := s.Takes.ListActiveSessions(ctx)
	if err != nil {
		return err
	}
	for _, a := range active {
		if a.RuntimeSlot == r.RuntimeSlot && !stageTerminal(a.State) {
			_, err := s.update(ctx, r, func(_ *StageReplay, p *replayProgress) {
				if p.AwaitingL1Since == nil {
					t := s.now()
					p.AwaitingL1Since = &t
				}
				p.LastError = "AWAITING_L1_RELEASE"
			})
			return err
		}
	}
	peak := s.PeakBudgetMiB
	if peak <= 0 {
		peak = stagePeakBudgetMiB
	}
	ttl := s.LeaseTTL
	if ttl <= 0 {
		ttl = defaultLeaseTTLSeconds
	}
	nonce := "replay-" + r.ReplayJobID
	dec, _, err := s.Leases.Acquire(ctx, StageAcquireRequest{
		IdempotencyKey: "replay-acquire-" + r.ReplayJobID, ConsumerKind: "world_stage_ue5", TaskID: r.ReplayJobID, AttemptID: nonce,
		StageID: "l2_cycles", CardCount: 1, K8sSlotsRequired: 1, PeakBudgetMiB: peak, StartupFreeMiB: peak, PriorityClass: "exclusive_batch",
		TTLSeconds: ttl, RunNonce: nonce,
	})
	if err != nil {
		if errors.Is(err, errDependency) {
			return err
		}
		// No card fits right now (for example both cards are settling after a release): stay queued
		// and retry, failing only if no card frees up within replayCardWait.
		if errors.Is(err, errLeaseTopology) && s.now().Sub(r.CreatedAt) < replayCardWait {
			return s.note(ctx, r, "WAITING_FOR_CARD")
		}
		return s.fail(ctx, r, "ACQUIRE_REJECTED: "+err.Error())
	}
	_, err = s.update(ctx, r, func(n *StageReplay, p *replayProgress) {
		n.State, n.LeaseID = ReplayLeasing, dec.LeaseID
		p.RunNonce, p.LastError = nonce, ""
		s.recordLease(n, p, dec)
	})
	return err
}

func (s *ReplayScheduler) recordLease(n *StageReplay, p *replayProgress, dec StageLeaseDecision) {
	p.LeaseState, p.LeaseVersion = dec.State, dec.Version
	if dec.Granted() && p.GrantedAt == nil {
		t := s.now()
		p.GrantedAt = &t
		n.FencingToken = dec.FencingToken
		p.GPUUUIDs = append([]string(nil), dec.GPUUUIDs...)
		p.NodeUID = dec.NodeUID
	}
}

func (s *ReplayScheduler) leaseOp(ctx context.Context, r StageReplay, p replayProgress, op func(version int64) (StageLeaseDecision, error)) (StageLeaseDecision, error) {
	version := p.LeaseVersion
	for attempt := 0; attempt < 3; attempt++ {
		dec, err := op(version)
		if !errors.Is(err, errLeaseVersionConflict) {
			return dec, err
		}
		cur, gerr := s.Leases.Get(ctx, r.LeaseID)
		if gerr != nil {
			return StageLeaseDecision{}, gerr
		}
		if r.FencingToken > 0 && cur.FencingToken > 0 && cur.FencingToken != r.FencingToken {
			return cur, errLeaseFencingRevoked
		}
		if cur.Terminal() {
			return cur, errLeaseNotActive
		}
		version = cur.Version
	}
	return StageLeaseDecision{}, errLeaseVersionConflict
}

func (s *ReplayScheduler) stepLeasing(ctx context.Context, r StageReplay) error {
	p := readProgress(r)
	if p.Settling {
		return s.settle(ctx, r, p)
	}
	if p.GrantedAt == nil {
		dec, err := s.Leases.Get(ctx, r.LeaseID)
		if err != nil {
			return err
		}
		if dec.Terminal() {
			return s.fail(ctx, r, "LEASE_"+strings.ToUpper(dec.State)+"_BEFORE_GRANT")
		}
		_, err = s.update(ctx, r, func(n *StageReplay, p *replayProgress) { s.recordLease(n, p, dec) })
		return err
	}
	deadline := s.BindDeadline
	if deadline <= 0 {
		deadline = UnboundBindDeadline
	}
	if p.BoundAt == nil && s.now().Sub(*p.GrantedAt) > deadline {
		return s.failSettling(ctx, r, "UNBOUND_BIND_DEADLINE")
	}
	if !p.Warmed {
		if err := s.Engine.WarmWorkload(ctx, r.LeaseID, CyclesWorkload); err != nil {
			if errors.Is(err, errDependency) && !strings.Contains(err.Error(), "LEASE_REQUIRED") && !strings.Contains(err.Error(), "APP_STOPPED") {
				return err
			}
			return s.failSettling(ctx, r, "WARM_REJECTED")
		}
		_, err := s.update(ctx, r, func(_ *StageReplay, p *replayProgress) { p.Warmed = true })
		return err
	}
	id, err := s.Cycles.Identity(ctx)
	if err != nil || !id.Ready || id.PodUID == "" || id.ContainerID == "" || id.BootID == "" {
		return nil // Pod not up yet; the bind deadline keeps running.
	}
	if id.ProtocolVersion != CyclesProtocol {
		return s.failSettling(ctx, r, "CYCLES_PROTOCOL_MISMATCH: "+id.ProtocolVersion)
	}
	if len(id.GPUUUIDs) == 0 {
		return s.failSettling(ctx, r, "ACTUAL_GPU_UUID_MISMATCH")
	}
	nodeUID := strings.TrimSpace(id.NodeUID)
	if nodeUID == "" {
		nodeUID = p.NodeUID
	}
	ttl := s.LeaseTTL
	if ttl <= 0 {
		ttl = defaultLeaseTTLSeconds
	}
	dec, err := s.leaseOp(ctx, r, p, func(version int64) (StageLeaseDecision, error) {
		return s.Leases.BindTarget(ctx, r.LeaseID, StageBindRequest{
			IdempotencyKey: fmt.Sprintf("replay-bind-%s-v%d", r.ReplayJobID, version), FencingToken: r.FencingToken, ExpectedVersion: version,
			TTLSeconds: ttl, NodeUID: nodeUID, PodUID: id.PodUID, ContainerID: id.ContainerID, BootID: id.BootID,
			ActualGPUUUIDs: id.GPUUUIDs, RunNonce: p.RunNonce,
		})
	})
	if err != nil {
		if errors.Is(err, errDependency) {
			return err
		}
		return s.failSettling(ctx, r, "BIND_TARGET_REJECTED: "+err.Error())
	}
	if !sameGPUSet(dec.GPUUUIDs, id.GPUUUIDs) {
		return s.failSettling(ctx, r, "ACTUAL_GPU_UUID_MISMATCH")
	}
	_, err = s.update(ctx, r, func(n *StageReplay, p *replayProgress) {
		s.recordLease(n, p, dec)
		t := s.now()
		n.State, n.PodUID, n.ContainerID, n.BootID = ReplayRendering, id.PodUID, id.ContainerID, id.BootID
		p.BoundAt, p.LastHeartbeatAt = &t, &t
	})
	return err
}

func (s *ReplayScheduler) stepRendering(ctx context.Context, r StageReplay) error {
	p := readProgress(r)
	if p.Settling {
		return s.settle(ctx, r, p)
	}
	plan, err := s.plan(r)
	if err != nil {
		return s.failSettling(ctx, r, "PLAN_UNREADABLE")
	}
	if !p.JobStarted {
		take, err := s.Takes.GetTake(ctx, r.OrganizationID, r.ProjectID, r.TakeID)
		if err != nil || take.State != "sealed" || take.SHA256 != plan.TakeSHA256 {
			return s.failSettling(ctx, r, "TAKE_NOT_REPLAYABLE")
		}
		pkgID := stageCookPackageID(plan.SetRevisionID, plan.StageRigSHA256, plan.SceneGLBSHA256, s.BasePackage)
		var track []dlss5TrackEntry
		if r.LookReproducibility == LookCyclesPlusDLSS5 {
			// A19: the leased Cycles Pod runs the L1 NGX daemon over its frames with this track.
			if plan.DLSS5Manifest == nil || int64(len(plan.DLSS5Manifest.EnhancerTrack)) != plan.FrameCount {
				return s.failSettling(ctx, r, "PLAN_UNREADABLE: plus replay without a full enhancer track")
			}
			track = plan.DLSS5Manifest.EnhancerTrack
		}
		job, err := s.Cycles.StartJob(ctx, r.ReplayJobID, pkgID, take.Payload, r.LookReproducibility, plan.Cycles.Samples, track)
		if err != nil {
			if errors.Is(err, errDependency) {
				return err
			}
			return s.failSettling(ctx, r, "CYCLES_JOB_REJECTED: "+job.Code)
		}
		_, err = s.update(ctx, r, func(_ *StageReplay, p *replayProgress) {
			t := s.now()
			p.JobStarted, p.RenderStartedAt, p.FrameCount = true, &t, int(plan.FrameCount)
		})
		return err
	}
	job, err := s.Cycles.Job(ctx, r.ReplayJobID)
	if err != nil {
		return err
	}
	switch job.State {
	case "done":
		_, err = s.update(ctx, r, func(_ *StageReplay, p *replayProgress) {
			t := s.now()
			p.FramesDone, p.RenderFinishedAt, p.RenderReceipt, p.Settling = job.FrameCount, &t, job.Receipt, true
			if p.FramesDone == 0 {
				p.FramesDone = p.FrameCount
			}
		})
		return err
	case "failed":
		return s.failSettling(ctx, r, "CYCLES_FAILED: "+job.Error)
	}
	// Still rendering: keep the lease alive.
	if p.LastHeartbeatAt == nil || s.now().Sub(*p.LastHeartbeatAt) >= replayHeartbeatEvery {
		ttl := s.LeaseTTL
		if ttl <= 0 {
			ttl = defaultLeaseTTLSeconds
		}
		dec, err := s.leaseOp(ctx, r, p, func(version int64) (StageLeaseDecision, error) {
			return s.Leases.Heartbeat(ctx, r.LeaseID, StageHeartbeatRequest{
				IdempotencyKey: fmt.Sprintf("replay-hb-%s-v%d", r.ReplayJobID, version), FencingToken: r.FencingToken, ExpectedVersion: version,
				TTLSeconds: ttl, PodUID: r.PodUID, ContainerID: r.ContainerID, BootID: r.BootID, RunNonce: p.RunNonce,
			})
		})
		if err != nil {
			if errors.Is(err, errDependency) {
				return err
			}
			return s.failSettling(ctx, r, "LEASE_LOST: "+err.Error())
		}
		_, err = s.update(ctx, r, func(n *StageReplay, p *replayProgress) {
			s.recordLease(n, p, dec)
			t := s.now()
			p.LastHeartbeatAt, p.FramesDone = &t, job.FramesDone
		})
		return err
	}
	if job.FramesDone != p.FramesDone {
		_, err = s.update(ctx, r, func(_ *StageReplay, p *replayProgress) { p.FramesDone = job.FramesDone })
	}
	return err
}

// settle reclaims the Cycles workload and releases the lease through the
// node-verified path, then moves the job on (publishing) or fails it.
func (s *ReplayScheduler) settle(ctx context.Context, r StageReplay, p replayProgress) error {
	if p.Warmed && !p.ScaledToZero {
		res, err := s.Engine.ReclaimWorkload(ctx, r.LeaseID, CyclesWorkload)
		if err != nil {
			return s.note(ctx, r, "RECLAIM: "+err.Error())
		}
		if !res.ScaledToZero {
			return s.note(ctx, r, "RECLAIM_PENDING")
		}
		_, err = s.update(ctx, r, func(_ *StageReplay, p *replayProgress) { p.ScaledToZero = true })
		return err
	}
	if !p.LeaseReleased && r.LeaseID != "" {
		lease, err := s.Leases.Get(ctx, r.LeaseID)
		if err != nil {
			return s.note(ctx, r, "LEASE_READ: "+err.Error())
		}
		mode := "container_exited"
		if !lease.Terminal() {
			bound := r.PodUID != "" && p.BoundAt != nil
			if !bound {
				mode = "abort_unstarted"
			}
			p.LeaseVersion = lease.Version
			dec, err := s.leaseOp(ctx, r, p, func(version int64) (StageLeaseDecision, error) {
				req := StageReleaseRequest{IdempotencyKey: fmt.Sprintf("replay-release-%s-v%d", r.ReplayJobID, version), FencingToken: r.FencingToken,
					ExpectedVersion: version, WorkerSettled: true, ReclaimMode: mode, RunNonce: p.RunNonce}
				if bound {
					req.PodUID, req.ContainerID, req.BootID = r.PodUID, r.ContainerID, r.BootID
					req.ReclaimProof = map[string]any{"mode": mode, "pod_uid": r.PodUID, "container_id": r.ContainerID, "boot_id": r.BootID,
						"gpu_uuids": p.GPUUUIDs, "scaled_to_zero": p.ScaledToZero, "workload": CyclesWorkload}
				}
				return s.Leases.Release(ctx, r.LeaseID, req)
			})
			if err != nil || dec.State != "released" {
				msg := "RELEASE_PENDING"
				if err != nil {
					msg = "RELEASE: " + err.Error()
				}
				return s.note(ctx, r, msg) // fail closed: retry next pass
			}
		}
		_, err = s.update(ctx, r, func(_ *StageReplay, p *replayProgress) { p.LeaseReleased, p.ReleaseMode = true, mode })
		return err
	}
	if p.PendingFailure != "" {
		return s.fail(ctx, r, p.PendingFailure)
	}
	// The plus branch was enhanced inside the same Cycles job (A19): both looks publish next.
	_, err := s.update(ctx, r, func(n *StageReplay, p *replayProgress) { n.State, p.Settling = ReplayPublishing, false })
	return err
}

type replayOutput struct {
	Name      string     `json:"name"`
	MediaType string     `json:"media_type"`
	Ref       ContentRef `json:"content_ref"`
	SHA256    string     `json:"sha256"`
	Bytes     int        `json:"bytes"`
	FrameID   *int64     `json:"frame_id,omitempty"`
	Index     *int       `json:"index,omitempty"`
}

func (s *ReplayScheduler) stepPublishing(ctx context.Context, r StageReplay) error {
	p := readProgress(r)
	plan, err := s.plan(r)
	if err != nil {
		return s.fail(ctx, r, "PLAN_UNREADABLE")
	}
	var receipt struct {
		Frames []struct {
			Index   int    `json:"index"`
			FrameID int64  `json:"frame_id"`
			PNG     string `json:"png"`
			SHA256  string `json:"sha256"`
		} `json:"frames"`
		Video struct {
			Path   string `json:"path"`
			SHA256 string `json:"sha256"`
		} `json:"video"`
		UE5Started  bool `json:"ue5_started"`
		PakRead     bool `json:"pak_read"`
		Enhancement *struct {
			Frames []struct {
				Index     int    `json:"index"`
				FrameID   int64  `json:"frame_id"`
				Enabled   bool   `json:"enabled"`
				NGXStatus int    `json:"ngx_status"`
				PNG       string `json:"png"`
				SHA256    string `json:"sha256"`
			} `json:"frames"`
			Video struct {
				Path   string `json:"path"`
				SHA256 string `json:"sha256"`
			} `json:"video"`
		} `json:"enhancement"`
	}
	if err := json.Unmarshal(p.RenderReceipt, &receipt); err != nil || len(receipt.Frames) == 0 || receipt.Video.Path == "" {
		return s.fail(ctx, r, "RENDER_RECEIPT_INVALID")
	}
	if receipt.UE5Started || receipt.PakRead {
		return s.fail(ctx, r, "RENDER_TOUCHED_UE5_ASSETS")
	}
	plus := r.LookReproducibility == LookCyclesPlusDLSS5
	type keyframe struct {
		index   int
		frameID int64
		rel     string
		sha     string
	}
	keyframes := make([]keyframe, len(receipt.Frames))
	for k, f := range receipt.Frames {
		keyframes[k] = keyframe{f.Index, f.FrameID, "cycles/frames/" + f.PNG, f.SHA256}
	}
	masterRel, masterSHA := "cycles/"+receipt.Video.Path, receipt.Video.SHA256
	if plus {
		// Never publish raw Cycles as plus: every frame must carry an enhancement record.
		e := receipt.Enhancement
		if e == nil || len(e.Frames) != len(receipt.Frames) || e.Video.Path == "" {
			return s.fail(ctx, r, "ENHANCEMENT_RECEIPT_INVALID")
		}
		for k, f := range e.Frames {
			if f.Index != receipt.Frames[k].Index || f.FrameID != receipt.Frames[k].FrameID || f.PNG == "" || (f.Enabled && f.NGXStatus != 0) {
				return s.fail(ctx, r, "ENHANCEMENT_RECEIPT_INVALID")
			}
			keyframes[k] = keyframe{f.Index, f.FrameID, "cycles/plus_frames/" + f.PNG, f.SHA256}
		}
		masterRel, masterSHA = "cycles/"+e.Video.Path, e.Video.SHA256
	}
	if p.WriteIDs == nil {
		p.WriteIDs = map[string]string{}
	}
	// Station Artifact requires a UUID request id (the principal is otherwise rejected with 403).
	reqID, err := uuid.NewV7()
	if err != nil {
		return err
	}
	auth := Authority{UserID: plan.RequestedBy, OrganizationID: r.OrganizationID, RequestID: reqID.String()}
	var outputs []replayOutput
	publish := func(name, rel, media, wantSHA string, max int64, frameID *int64, index *int) error {
		data, err := s.Files.Fetch(ctx, r.ReplayJobID, rel, max)
		if err != nil {
			return err
		}
		sum := sha256Hex(data)
		if wantSHA != "" && sum != wantSHA {
			return fmt.Errorf("%w: %s sha256 differs from the render receipt", errInvalid, rel)
		}
		wid := p.WriteIDs[name]
		if wid == "" {
			v, err := uuid.NewV7()
			if err != nil {
				return err
			}
			wid = v.String()
			p.WriteIDs[name] = wid
			if _, err := s.update(ctx, r, func(_ *StageReplay, q *replayProgress) { q.WriteIDs = p.WriteIDs }); err != nil {
				return err
			}
		}
		rc, err := s.Artifacts.UploadImmutable(ctx, auth, wid, r.ProjectID, media, data)
		if err != nil {
			return err
		}
		if rc.SHA256 != "" && rc.SHA256 != sum {
			return fmt.Errorf("%w: artifact reported a different sha256 for %s", errInvalid, rel)
		}
		outputs = append(outputs, replayOutput{Name: name, MediaType: media, Ref: ContentRef{StoreID: rc.StoreID, ArtifactID: rc.ArtifactID, VersionID: rc.VersionID},
			SHA256: sum, Bytes: len(data), FrameID: frameID, Index: index})
		return nil
	}
	if err := publish("master_mp4", masterRel, "video/mp4", masterSHA, replayMaxMasterBytes, nil, nil); err != nil {
		return s.publishErr(ctx, r, err)
	}
	if plus {
		// The un-enhanced Cycles master is kept next to the plus master (design 6.2).
		if err := publish("raw_master_mp4", "cycles/"+receipt.Video.Path, "video/mp4", receipt.Video.SHA256, replayMaxMasterBytes, nil, nil); err != nil {
			return s.publishErr(ctx, r, err)
		}
	}
	n := len(receipt.Frames)
	for _, k := range []int{0, n / 2, n - 1} {
		f := keyframes[k]
		fid, idx := f.frameID, f.index
		name := fmt.Sprintf("keyframe_%04d", f.index)
		already := false
		for _, o := range outputs {
			already = already || o.Name == name
		}
		if already {
			continue
		}
		if err := publish(name, f.rel, "image/png", f.sha, replayMaxFrameBytes, &fid, &idx); err != nil {
			return s.publishErr(ctx, r, err)
		}
	}
	if err := publish("render_receipt", "cycles/receipt.json", "application/json", "", replayMaxReceiptBytes, nil, nil); err != nil {
		return s.publishErr(ctx, r, err)
	}
	// A19: commit the outputs as a new project revision (replays/<job>/) so every surface can read
	// them with a project-revision scope. The commit id is persisted once, so retries are idempotent.
	if p.CommitID == "" {
		v, err := uuid.NewV7()
		if err != nil {
			return err
		}
		p.CommitID = v.String()
		if _, err := s.update(ctx, r, func(_ *StageReplay, q *replayProgress) { q.CommitID = p.CommitID }); err != nil {
			return err
		}
	}
	revisionID, err := s.commitOutputs(ctx, auth, r, p.CommitID, outputs)
	if err != nil {
		return s.publishErr(ctx, r, err)
	}
	outRaw, _ := json.Marshal(map[string]any{"outputs": outputs, "frame_count": n, "fps": plan.FPS, "look_reproducibility": r.LookReproducibility,
		"project_revision_id": revisionID})
	_, err = s.update(ctx, r, func(n *StageReplay, q *replayProgress) {
		n.State, n.Outputs, n.Receipt = ReplayDone, outRaw, p.RenderReceipt
		q.LastError = ""
	})
	return err
}

var replayExt = map[string]string{"video/mp4": ".mp4", "image/png": ".png", "application/json": ".json"}

func (s *ReplayScheduler) commitOutputs(ctx context.Context, auth Authority, r StageReplay, commitID string, outputs []replayOutput) (string, error) {
	if s.Projects == nil {
		return "", fmt.Errorf("%w: project service not configured", errDependency)
	}
	proj, err := s.Projects.Open(ctx, auth, r.ProjectID, "", true)
	if err != nil {
		return "", err
	}
	existing := map[string]string{}
	for _, f := range proj.Manifest.Files {
		existing[strings.ToLower(f.Path)] = f.FileID
	}
	upserts := make([]map[string]any, 0, len(outputs))
	for _, o := range outputs {
		p := "replays/" + r.ReplayJobID + "/" + o.Name + replayExt[o.MediaType]
		e := map[string]any{"path": p, "role": "l2_replay", "content_ref": map[string]any{
			"store_id": o.Ref.StoreID, "artifact_id": o.Ref.ArtifactID, "version_id": o.Ref.VersionID}}
		if id, ok := existing[strings.ToLower(p)]; ok && validUUID(id) {
			e["file_id"] = id
		}
		upserts = append(upserts, e)
	}
	res, err := s.Projects.Commit(ctx, auth, map[string]any{"project_id": r.ProjectID, "expected_revision_id": proj.HeadRevisionID,
		"commit_id": commitID, "changes": map[string]any{"upsert_files": upserts}})
	if err != nil {
		if errors.Is(err, errConflict) {
			// The head moved: retry on the next pass against the new head with the same commit id.
			return "", fmt.Errorf("%w: project head moved", errDependency)
		}
		return "", err
	}
	if res.ProjectID != r.ProjectID || !validUUID(res.RevisionID) {
		return "", fmt.Errorf("%w: malformed commit result", errDependency)
	}
	return res.RevisionID, nil
}

func (s *ReplayScheduler) publishErr(ctx context.Context, r StageReplay, err error) error {
	if errors.Is(err, errDependency) {
		return s.note(ctx, r, "PUBLISH: "+err.Error())
	}
	return s.fail(ctx, r, "PUBLISH_FAILED: "+err.Error())
}

// replayView is the replay_status answer (no lease internals beyond the state).
func replayView(r StageReplay) map[string]any {
	p := readProgress(r)
	out := map[string]any{"replay_job_id": r.ReplayJobID, "project_id": r.ProjectID, "take_id": r.TakeID, "state": r.State,
		"look_reproducibility": r.LookReproducibility, "frames_done": p.FramesDone, "frame_count": p.FrameCount,
		"awaiting_l1_release": r.State == ReplayQueued && p.LastError == "AWAITING_L1_RELEASE", "created_at": r.CreatedAt, "updated_at": r.UpdatedAt}
	if r.FailureReason != "" {
		out["failure_reason"] = r.FailureReason
	}
	if len(r.Outputs) > 0 {
		out["outputs"] = json.RawMessage(r.Outputs)
	}
	if r.FinishedAt != nil {
		out["finished_at"] = r.FinishedAt
	}
	return out
}

// replaySchedulerFromEnv enables persisted L2 execution when the stage control
// plane, the replay coordinator and the Cycles worker are all configured.
func replaySchedulerFromEnv(stage *StageControlPlane, artifacts ArtifactUploader) (*ReplayScheduler, error) {
	if stage == nil || artifacts == nil || strings.EqualFold(strings.TrimSpace(os.Getenv("WORLD_STAGE_REPLAY_SCHEDULER")), "off") {
		return nil, nil
	}
	store, ok := stage.Store.(StageReplayStore)
	engine, ok2 := stage.Engine.(StageWorkloadEngine)
	if !ok || !ok2 || stage.Leases == nil {
		return nil, nil
	}
	token, ca := os.Getenv("WORLD_STAGE_REPLAY_TOKEN"), os.Getenv("WORLD_STAGE_REPLAY_CA_FILE")
	cyclesURL := strings.TrimSpace(os.Getenv("WORLD_STAGE_CYCLES_URL"))
	if cyclesURL == "" {
		cyclesURL = "http://world-stage-cycles.verdantflare-app.svc.cluster.local:8000"
	}
	cycles, err := NewHTTPCyclesClient(cyclesURL, token, ca)
	if err != nil {
		return nil, err
	}
	files, err := NewHTTPReplayFiles(os.Getenv("WORLD_STAGE_REPLAY_URL"), token, ca)
	if err != nil || files == nil || cycles == nil {
		return nil, err
	}
	peak := int64(16384)
	if v, err := strconv.ParseInt(strings.TrimSpace(os.Getenv("WORLD_STAGE_CYCLES_PEAK_MIB")), 10, 64); err == nil && v > 0 {
		peak = v
	}
	return &ReplayScheduler{Store: store, Takes: stage.Store, Leases: stage.Leases, Engine: engine, Cycles: cycles, Files: files, Artifacts: artifacts, Projects: stage.Projects,
		BasePackage: stage.BasePackage, PeakBudgetMiB: peak, LeaseTTL: stage.LeaseTTLSeconds, Log: slog.Default()}, nil
}
