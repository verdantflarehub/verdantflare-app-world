package main

// Stage Control Plane: the single state authority for L1 live-stage sessions
// (design §5.1–§5.6). Public operations validate and persist intents; the
// reconciler (stage_lease_reconciler.go) drives external side effects.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/cyberphone/json-canonicalization/go/src/webpki.org/jsoncanonicalizer"
	"github.com/google/uuid"
)

// StageCookRequest identifies an immutable incremental StagePkg.
type StageCookRequest struct {
	PackageID      string `json:"pkg_id"`
	SetRevisionID  string `json:"set_revision_id"`
	RigSHA256      string `json:"rig_sha256"`
	SceneGLBSHA256 string `json:"scene_glb_sha256"`
	BasePackage    string `json:"base_package"`
}

// StageCookStatus is the cook pipeline state: ready | running | failed.
type StageCookStatus struct {
	State          string `json:"state"`
	Job            string `json:"job,omitempty"`
	Reason         string `json:"reason,omitempty"`
	CacheKey       string `json:"cache_key,omitempty"`
	ManifestSHA256 string `json:"manifest_sha256,omitempty"`
}

// StageCooker ensures the -DLCName incremental package exists (cooking only
// when the target revision has no cached StagePkg).
type StageCooker interface {
	Ensure(ctx context.Context, req StageCookRequest) (StageCookStatus, error)
}

// StagePackageLoader resolves a set revision into a package source plus the
// relative path of rig/stage_rig.json inside it.
type StagePackageLoader interface {
	Load(ctx context.Context, auth Authority, projectID, setRevisionID string) (StagePackageSource, string, error)
}

// StageControlPlane owns stage sessions.
type StageControlPlane struct {
	Store     StageStore
	Projects  ProjectClient
	Artifacts ArtifactClient
	Packages  StagePackageLoader
	Leases    StageLeaseClient
	Holds     StageHoldClient
	Engine    StageEngineClient
	Runtime   StageRuntimeClient
	Cooker    StageCooker

	Second            *StageControlPlane
	GPUInventory      []string
	SceneLookup       stageSceneLookup
	Slot              string
	BasePackage       string
	CookInputDir      string
	CookBase          *StageCookBase
	IdleTimeout       time.Duration
	BindDeadline      time.Duration
	SettleDeadline    time.Duration
	Cooldown          time.Duration
	HeartbeatInterval time.Duration
	LeaseTTLSeconds   int64
	RuntimeLossGrace  time.Duration
	PeakBudgetMiB     int64
	Now               func() time.Time

	sessionLocks sync.Map // session_id -> *sync.Mutex (serializes reconcile + lease ops)
	splitMu      sync.Mutex
	splitSeq     map[string]int64 // session_id/seat_generation -> last accepted seq
	splitPending map[string]pendingSplit
	runtimeLost  sync.Map // session_id -> time.Time first unreachable
}

type pendingSplit struct {
	generation, seatGeneration, seq int64
	x                               float64
}

func (cp *StageControlPlane) now() time.Time { return stageNow(cp.Now) }

const secondSlot = DefaultStageSlot + "-2"

func (cp *StageControlPlane) target(s StageSession) *StageControlPlane {
	if s.RuntimeSlot == secondSlot && cp.Slot != secondSlot {
		if cp.Second == nil {
			return &StageControlPlane{}
		}
		return cp.Second
	}
	return cp
}
func (cp *StageControlPlane) slot() string {
	if cp.Slot != "" {
		return cp.Slot
	}
	return DefaultStageSlot
}

func (cp *StageControlPlane) dur(v, def time.Duration) time.Duration {
	if v > 0 {
		return v
	}
	return def
}

func (cp *StageControlPlane) lockSession(id string) func() {
	v, _ := cp.sessionLocks.LoadOrStore(id, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// canonicalDigest hashes the RFC 8785 canonical JSON form of v.
func canonicalDigest(v any) (string, []byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", nil, err
	}
	canonical, err := jsoncanonicalizer.Transform(raw)
	if err != nil {
		return "", nil, err
	}
	return sha256Hex(canonical), canonical, nil
}

// authorize checks the caller's project permission before any idempotency
// lookup. Cross-organization or unauthorized projects are uniformly invisible.
func (cp *StageControlPlane) authorize(ctx context.Context, auth Authority, projectID string, write bool) error {
	if strings.TrimSpace(auth.UserID) == "" || strings.TrimSpace(auth.OrganizationID) == "" || strings.TrimSpace(projectID) == "" {
		return errStageNotFound
	}
	if cp.Projects == nil {
		return stageErr(http.StatusServiceUnavailable, "DEPENDENCY_UNAVAILABLE", "project authority unavailable")
	}
	resp, err := cp.Projects.Open(ctx, auth, projectID, "", write)
	if err != nil {
		if errors.Is(err, errForbidden) || errors.Is(err, errNotFound) {
			return errStageNotFound
		}
		return asStageError(err)
	}
	if resp.ProjectID != "" && resp.ProjectID != projectID {
		return errStageNotFound
	}
	if write && !resp.CanWrite {
		return errStageNotFound
	}
	return nil
}

// StageOpenRequest is the world.stage.open input.
type StageOpenRequest struct {
	AssetHint       string        `json:"-"`
	ProjectID       string        `json:"project_id"`
	SetRevisionID   string        `json:"set_revision_id"`
	IdempotencyKey  string        `json:"idempotency_key"`
	InitialEnhancer *EnhancerSpec `json:"initial_enhancer,omitempty"`
	IdleTimeoutSec  int           `json:"idle_timeout_sec,omitempty"`
	// HoldUntil keeps the stage warm on an exclusive card until this time.
	HoldUntil *time.Time `json:"hold_until,omitempty"`
}

// StageOpenResult is returned by Open.
type StageOpenResult struct {
	Session  StageSession `json:"session"`
	Replayed bool         `json:"replayed"`
}

func validStageKey(field, v string) *StageError {
	if strings.TrimSpace(v) == "" || len(v) > 256 || strings.ContainsAny(v, "\x00\r\n") {
		return stageFieldErr(http.StatusBadRequest, "INVALID_ARGUMENT", field, "must be 1..256 printable characters")
	}
	return nil
}

// Open validates the Stage Rig (fail-closed, before any GPU lease) and
// idempotently creates or replays the session.
func (cp *StageControlPlane) Open(ctx context.Context, auth Authority, req StageOpenRequest) (StageOpenResult, error) {
	if e := validStageKey("project_id", req.ProjectID); e != nil {
		return StageOpenResult{}, e
	}
	if e := validStageKey("set_revision_id", req.SetRevisionID); e != nil {
		return StageOpenResult{}, e
	}
	if e := validStageKey("idempotency_key", req.IdempotencyKey); e != nil {
		return StageOpenResult{}, e
	}
	if err := cp.authorize(ctx, auth, req.ProjectID, true); err != nil {
		return StageOpenResult{}, err
	}
	spec := DefaultEnhancerSpec()
	if req.InitialEnhancer != nil {
		spec = *req.InitialEnhancer
	}
	if e := spec.Validate("initial_enhancer"); e != nil {
		return StageOpenResult{}, e
	}
	if spec.Transport == "e2" {
		return StageOpenResult{}, stageFieldErr(http.StatusUnprocessableEntity, "ENHANCER_TRANSPORT_UNSUPPORTED", "initial_enhancer.transport", "e2 is %s; supported transports are e0|e1", StageE2Status)
	}
	idle := req.IdleTimeoutSec
	if idle == 0 {
		idle = int(cp.dur(cp.IdleTimeout, DefaultIdleTimeout) / time.Second)
	}
	if idle < 1 || idle > 86400 {
		return StageOpenResult{}, stageFieldErr(http.StatusBadRequest, "INVALID_ARGUMENT", "idle_timeout_sec", "must be within 1..86400")
	}
	if req.HoldUntil != nil && !req.HoldUntil.After(cp.now().Add(time.Minute)) {
		return StageOpenResult{}, stageFieldErr(http.StatusBadRequest, "INVALID_ARGUMENT", "hold_until", "must be at least one minute in the future")
	}
	configKey := stageConfigKey(req.SetRevisionID, spec)
	if cp.Holds != nil {
		// A held stage of the same project and revision is reattached, not restarted.
		held, ok, err := cp.findHeldSession(ctx, auth.OrganizationID, req.ProjectID, req.SetRevisionID)
		if err != nil {
			return StageOpenResult{}, err
		}
		if ok {
			return StageOpenResult{Session: held, Replayed: true}, nil
		}
	}
	if cp.Packages == nil {
		return StageOpenResult{}, stageErr(http.StatusServiceUnavailable, "DEPENDENCY_UNAVAILABLE", "set package loader unavailable")
	}
	src, rigPath, err := cp.Packages.Load(ctx, auth, req.ProjectID, req.SetRevisionID)
	if err != nil {
		var re *StageRigError
		if errors.As(err, &re) {
			return StageOpenResult{}, re.StageError()
		}
		return StageOpenResult{}, asStageError(err)
	}
	rig, rerr := ValidateStageRigPackage(src, rigPath)
	if rerr != nil {
		return StageOpenResult{}, rerr.StageError()
	}
	if cp.CookInputDir != "" {
		id := stageCookPackageID(req.SetRevisionID, rig.RigSHA256, rig.Backdrop.SceneGLB.SHA256, cp.BasePackage)
		if err := publishStageCookInputs(cp.CookInputDir, id, src, rigPath, rig); err != nil {
			return StageOpenResult{}, stageErr(http.StatusServiceUnavailable, "DEPENDENCY_UNAVAILABLE", "unable to stage verified Cook inputs")
		}
	}
	digest, _, err := canonicalDigest(map[string]any{
		"project_id": req.ProjectID, "set_revision_id": req.SetRevisionID, "initial_enhancer": spec,
		"idle_timeout_sec": idle, "rig_sha256": rig.RigSHA256, "scene_glb_sha256": rig.Backdrop.SceneGLB.SHA256, "runtime_slot": cp.slot(),
	})
	if err != nil {
		return StageOpenResult{}, err
	}
	now := cp.now()
	lights := map[string]StageLightState{}
	for _, l := range rig.Lights {
		lights[l.LightID] = lightStateFromRig(l)
	}
	cameras := map[string]StageCameraState{}
	var cam StageCameraState
	for i, c := range rig.Cameras {
		st := cameraStateFromRig(c)
		cameras[c.CameraID] = st
		if i == 0 {
			cam = st
		}
	}
	s := StageSession{
		OrganizationID: auth.OrganizationID, ProjectID: req.ProjectID, SessionID: "stg_" + strings.ReplaceAll(uuid.NewString(), "-", ""),
		SetRevisionID: req.SetRevisionID, IdempotencyKey: req.IdempotencyKey, InputDigest: digest, RequestedBy: auth.UserID,
		RuntimeSlot: cp.slot(), State: StageQueued, Generation: 1, RunNonce: strings.ReplaceAll(uuid.NewString(), "-", ""),
		GPUUUIDs: []string{}, SeatGeneration: 1, IdleTimeoutSec: idle, LastActivityAt: now,
		Control: StageControl{AssetHint: req.AssetHint,
			Rig: StageRigSummary{RigSHA256: rig.RigSHA256, SceneGLBSHA256: rig.Backdrop.SceneGLB.SHA256, ManualEV100: rig.ColorPipeline.ManualEV100,
				ViewTransform: rig.ColorPipeline.ViewTransform, WorkingSpace: rig.ColorPipeline.WorkingSpace, Lights: rig.Lights, Cameras: rig.Cameras},
			Enhancer: EnhancerState{Spec: spec, ActiveMode: "off", WorkerGeneration: 1,
				Capabilities: EnhancerCapabilities{ActiveTransport: "e0", SupportedTransports: []string{"e0"}, E2Status: StageE2Status, RuntimeVersion: StageNGXRuntime, Preset: StagePreset, UnavailableReason: "not_negotiated"}},
			Seat:    StageSeat{DirectorUserID: auth.UserID, Generation: 1},
			Lights:  lights,
			Camera:  cam,
			Cameras: cameras,
		},
	}
	hold, err := cp.resolveHold(ctx, auth, req, configKey)
	if err != nil {
		return StageOpenResult{}, asStageError(err)
	}
	if hold != nil {
		s.Control.Hold, s.Control.BudgetMiB = hold, hold.BudgetMiB
	} else {
		s.Control.BudgetMiB, _ = cp.stageBudget(ctx, configKey)
	}
	if size, link, e := src.Lstat("collision.json"); e == nil && !link && size > 0 && size <= 4<<20 {
		if file, e := src.Open("collision.json"); e == nil {
			raw, e := io.ReadAll(io.LimitReader(file, size+1))
			file.Close()
			if e == nil && int64(len(raw)) == size && json.Valid(raw) && bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
				s.Control.Collision = raw
			}
		}
	}
	s.dual = cp.Second != nil
	out, replayed, err := cp.Store.OpenSession(ctx, s)
	if err != nil {
		if hold != nil && req.HoldUntil != nil && cp.Holds != nil {
			_, _ = cp.Holds.ReleaseHold(ctx, hold.HoldID, auth.UserID)
		}
		return StageOpenResult{}, err
	}
	return StageOpenResult{Session: out, Replayed: replayed}, nil
}

func lightStateFromRig(l StageRigLight) StageLightState {
	st := StageLightState{LightID: l.LightID, Kind: l.Kind, PositionM: l.PositionM, RotationXYZW: l.RotationXYZW, Kelvin: l.Kelvin, TintRGB: l.TintRGB, Enabled: true}
	switch {
	case l.IlluminanceLux != nil:
		st.Unit, st.Intensity = "lux", *l.IlluminanceLux
	case l.LuminousIntensityCd != nil:
		st.Unit, st.Intensity = "cd", *l.LuminousIntensityCd
	case l.LuminousFluxLm != nil:
		st.Unit, st.Intensity = "lm", *l.LuminousFluxLm
	}
	if l.Enabled != nil {
		st.Enabled = *l.Enabled
	}
	return st
}

func cameraStateFromRig(c StageRigCamera) StageCameraState {
	return StageCameraState{CameraID: c.CameraID, PositionM: c.PositionM, RotationXYZW: c.RotationXYZW, SensorWidthMM: c.SensorWidthMM, SensorHeightMM: c.SensorHeightMM, FocalLengthMM: c.FocalLengthMM, ClipNearM: c.ClipNearM, ClipFarM: c.ClipFarM}
}

// StageStatusView is the world.stage.status payload.
type StageStatusView struct {
	Progress          string                      `json:"progress,omitempty"`
	Collision         bool                        `json:"collision"`
	SessionID         string                      `json:"session_id"`
	ProjectID         string                      `json:"project_id"`
	SetRevisionID     string                      `json:"set_revision_id"`
	State             string                      `json:"state"`
	Generation        int64                       `json:"generation"`
	SealingReason     string                      `json:"sealing_reason,omitempty"`
	FailureReason     string                      `json:"failure_reason,omitempty"`
	LeaseID           string                      `json:"lease_id,omitempty"`
	LeaseRemainingSec *float64                    `json:"lease_remaining_sec,omitempty"`
	IdleTimeoutSec    int                         `json:"idle_timeout_sec"`
	IdleRemainingSec  float64                     `json:"idle_remaining_sec"`
	Enhancer          EnhancerState               `json:"enhancer"`
	Seat              StageSeat                   `json:"seat"`
	Lights            map[string]StageLightState  `json:"lights"`
	Camera            StageCameraState            `json:"camera"`
	Cameras           map[string]StageCameraState `json:"cameras"`
	CommandSeq        int64                       `json:"command_seq"`
	Telemetry         *StageTelemetry             `json:"telemetry,omitempty"`
	RTCConfig         map[string]any              `json:"rtc_config,omitempty"`
	CleanupReceipt    json.RawMessage             `json:"cleanup_receipt,omitempty"`
	SettleOverdue     bool                        `json:"settle_overdue,omitempty"`
	Hold              *StageHold                  `json:"hold,omitempty"`
}

// Status returns the session view (read permission only).
func (cp *StageControlPlane) Status(ctx context.Context, auth Authority, projectID, sessionID string) (StageStatusView, error) {
	if err := cp.authorize(ctx, auth, projectID, false); err != nil {
		return StageStatusView{}, err
	}
	s, err := cp.Store.GetSession(ctx, auth.OrganizationID, projectID, sessionID)
	if err != nil {
		return StageStatusView{}, err
	}
	now := cp.now()
	v := StageStatusView{Progress: stageProgress(s), Collision: len(s.Control.Collision) > 0, SessionID: s.SessionID, ProjectID: s.ProjectID, SetRevisionID: s.SetRevisionID, State: s.State, Generation: s.Generation,
		SealingReason: s.SealingReason, FailureReason: s.FailureReason, LeaseID: s.LeaseID, IdleTimeoutSec: s.IdleTimeoutSec,
		Enhancer: s.Control.Enhancer, Seat: s.Control.Seat, Lights: s.Control.Lights, Camera: s.Control.Camera, Cameras: s.Control.Cameras,
		CommandSeq: s.CommandSeq, RTCConfig: s.Control.RTCConfig, CleanupReceipt: s.CleanupReceipt, SettleOverdue: s.Control.Reclaim.Overdue, Hold: s.Control.Hold}
	v.IdleRemainingSec = math.Max(0, float64(s.IdleTimeoutSec)-now.Sub(s.LastActivityAt).Seconds())
	if exp, err := time.Parse(time.RFC3339Nano, s.Control.LeaseExpiresAt); err == nil && !stageTerminal(s.State) {
		rem := math.Max(0, exp.Sub(now).Seconds())
		v.LeaseRemainingSec = &rem
	}
	if s.State == StageStreaming && cp.target(s).Runtime != nil {
		tctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		if t, err := cp.target(s).Runtime.Telemetry(tctx); err == nil {
			v.Telemetry = &t
		}
		cancel()
	}
	return v, nil
}

// Touch records validated user activity (MCP command or browser keep-alive).
// Scheduler heartbeats never call this, so they never extend business idle.
func (cp *StageControlPlane) Touch(ctx context.Context, auth Authority, projectID, sessionID string) error {
	if err := cp.authorize(ctx, auth, projectID, false); err != nil {
		return err
	}
	_, err := cp.Store.MutateSession(ctx, auth.OrganizationID, projectID, sessionID, func(s *StageSession) error {
		if s.State == StageSealing {
			return errStageClosing
		}
		if stageTerminal(s.State) {
			return errStageClosed
		}
		s.LastActivityAt = cp.now()
		return nil
	})
	return err
}

// Close fences the session into sealing; the reconciler settles resources.
// A held stage stays warm unless releaseHold is set (see CloseWithHold).
func (cp *StageControlPlane) Close(ctx context.Context, auth Authority, projectID, sessionID string) (StageSession, error) {
	return cp.CloseWithHold(ctx, auth, projectID, sessionID, false)
}

// CloseWithHold seals the session; for a held stage it only detaches unless
// releaseHold is true, in which case the hold is released first.
func (cp *StageControlPlane) CloseWithHold(ctx context.Context, auth Authority, projectID, sessionID string, releaseHold bool) (StageSession, error) {
	if err := cp.authorize(ctx, auth, projectID, true); err != nil {
		return StageSession{}, err
	}
	cur, err := cp.Store.GetSession(ctx, auth.OrganizationID, projectID, sessionID)
	if err != nil {
		return StageSession{}, err
	}
	if cur.Control.Hold.active() {
		if !releaseHold {
			return cur, nil
		}
		if cp.target(cur).Holds != nil {
			if _, err := cp.target(cur).Holds.ReleaseHold(ctx, cur.Control.Hold.HoldID, auth.UserID); err != nil && !errors.Is(err, errLeaseNotFound) {
				return StageSession{}, err
			}
		}
	}
	return cp.Store.MutateSession(ctx, auth.OrganizationID, projectID, sessionID, func(s *StageSession) error {
		if stageTerminal(s.State) || s.State == StageSealing {
			return nil
		}
		if s.Control.Hold != nil {
			s.Control.Hold.State = "ending"
		}
		cp.beginSealing(s, SealUserClose, "")
		return nil
	})
}

// beginSealing installs the business fence; from here every control write is
// refused with STAGE_SESSION_CLOSING.
func (cp *StageControlPlane) beginSealing(s *StageSession, reason, failure string) {
	now := cp.now()
	s.State = StageSealing
	s.SealingReason = reason
	s.SealingStartedAt = &now
	if failure != "" {
		s.FailureReason = failure
	}
	s.Generation++
}

func requireStreaming(s *StageSession) error {
	switch s.State {
	case StageStreaming:
		return nil
	case StageSealing:
		return errStageClosing
	case StageClosed, StageFailed:
		return errStageClosed
	}
	return errStageNotStreaming
}

// StageCommandResult is returned for runtime control commands.
type StageCommandResult struct {
	SessionID      string          `json:"session_id"`
	CommandSeq     int64           `json:"command_seq"`
	Generation     int64           `json:"generation"`
	Status         string          `json:"status"`
	AppliedFrameID *int64          `json:"applied_frame_id,omitempty"`
	HistoryReset   bool            `json:"history_reset"`
	Replayed       bool            `json:"replayed"`
	Enhancer       *EnhancerState  `json:"enhancer,omitempty"`
	Applied        json.RawMessage `json:"applied,omitempty"`
}

type stagePrepare func(s *StageSession, cmd *StageCommand) (StageRuntimeCommand, error)
type stageApplied func(s *StageSession, cmd *StageCommand, rc StageRuntimeCommand)

// runCommand implements the persisted-intent command protocol:
//  1. under the session lock: authorize state, allocate a monotonic
//     command_seq for the current generation, persist the pending command;
//  2. without any database lock: call the runtime adapter;
//  3. accept the receipt only if it matches (generation, command_seq) and the
//     session is still streaming in the same generation (CAS); otherwise the
//     command is recorded as superseded and can never resurrect the session.
func (cp *StageControlPlane) runCommand(ctx context.Context, auth Authority, projectID, sessionID, kind, idemKey string, request any, prepare stagePrepare, applied stageApplied) (StageCommandResult, error) {
	if err := cp.authorize(ctx, auth, projectID, true); err != nil {
		return StageCommandResult{}, err
	}
	if idemKey != "" {
		if e := validStageKey("idempotency_key", idemKey); e != nil {
			return StageCommandResult{}, e
		}
	}
	digest, _, err := canonicalDigest(map[string]any{"kind": kind, "request": request})
	if err != nil {
		return StageCommandResult{}, stageErr(http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "request must contain only finite JSON values")
	}
	var rc StageRuntimeCommand
	s, cmd, replayed, err := cp.Store.AppendCommand(ctx, auth.OrganizationID, projectID, sessionID, StageCommand{Kind: kind, IdempotencyKey: idemKey, RequestDigest: digest}, func(s *StageSession, c *StageCommand) error {
		if err := requireStreaming(s); err != nil {
			return err
		}
		s.LastActivityAt = cp.now()
		var err error
		if rc, err = prepare(s, c); err != nil {
			return err
		}
		rc.SessionGeneration, rc.CommandSeq, rc.Kind = c.Generation, c.CommandSeq, kind
		c.HistoryReset = rc.HistoryReset
		c.Payload, err = json.Marshal(rc)
		return err
	})
	if err != nil {
		return StageCommandResult{}, err
	}
	if replayed {
		switch cmd.Status {
		case "applied":
			return commandResult(s, cmd, true), nil
		case "rejected", "superseded":
			return commandResult(s, cmd, true), errStageStaleGen
		}
		if err := requireStreaming(&s); err != nil {
			return StageCommandResult{}, err
		}
		if err := json.Unmarshal(cmd.Payload, &rc); err != nil {
			return StageCommandResult{}, fmt.Errorf("%w: pending command payload unreadable", errStageInvalidStorage)
		}
	}
	return cp.applyAndSettle(ctx, auth.OrganizationID, projectID, sessionID, cmd, rc, applied, replayed)
}

func (cp *StageControlPlane) applyAndSettle(ctx context.Context, orgID, projectID, sessionID string, cmd StageCommand, rc StageRuntimeCommand, applied stageApplied, replayed bool) (StageCommandResult, error) {
	s, loadErr := cp.Store.GetSession(ctx, orgID, projectID, sessionID)
	if loadErr != nil {
		return StageCommandResult{}, loadErr
	}
	if cp.target(s).Runtime == nil {
		return StageCommandResult{}, stageErr(http.StatusServiceUnavailable, "RUNTIME_UNAVAILABLE", "stage runtime adapter unavailable")
	}
	receipt, err := cp.target(s).Runtime.Apply(ctx, rc)
	if err != nil {
		// Leave the command pending: a retry with the same idempotency key
		// resumes with the identical (generation, command_seq) body.
		return StageCommandResult{SessionID: sessionID, CommandSeq: cmd.CommandSeq, Generation: cmd.Generation, Status: "pending"}, stageErr(http.StatusServiceUnavailable, "RUNTIME_UNAVAILABLE", "runtime did not acknowledge command %d", cmd.CommandSeq)
	}
	if receipt.CommandSeq != cmd.CommandSeq || receipt.SessionGeneration != cmd.Generation || receipt.AppliedFrameID < 0 {
		_, _, _ = cp.Store.SettleCommand(ctx, orgID, projectID, sessionID, cmd.CommandSeq, func(s *StageSession, c *StageCommand) error {
			c.Status = "rejected"
			return nil
		})
		return StageCommandResult{}, stageErr(http.StatusBadGateway, "RUNTIME_RECEIPT_MISMATCH", "runtime receipt does not match command %d generation %d", cmd.CommandSeq, cmd.Generation)
	}
	s, settled, err := cp.Store.SettleCommand(ctx, orgID, projectID, sessionID, cmd.CommandSeq, func(s *StageSession, c *StageCommand) error {
		if c.Status != "pending" {
			return nil
		}
		if s.State != StageStreaming || s.Generation != c.Generation {
			c.Status = "superseded"
			return nil
		}
		now := cp.now()
		frame := receipt.AppliedFrameID
		c.Status, c.AppliedFrameID, c.AppliedAt = "applied", &frame, &now
		c.AppliedPayload = c.Payload
		if frame > s.Control.LastFrameID {
			s.Control.LastFrameID = frame
		}
		if applied != nil {
			applied(s, c, rc)
		}
		return nil
	})
	if err != nil {
		return StageCommandResult{}, err
	}
	if settled.Status == "superseded" || settled.Status == "rejected" {
		if s.State == StageSealing {
			return commandResult(s, settled, replayed), errStageClosing
		}
		return commandResult(s, settled, replayed), errStageStaleGen
	}
	return commandResult(s, settled, replayed), nil
}

func commandResult(s StageSession, c StageCommand, replayed bool) StageCommandResult {
	r := StageCommandResult{SessionID: s.SessionID, CommandSeq: c.CommandSeq, Generation: c.Generation, Status: c.Status, AppliedFrameID: c.AppliedFrameID, HistoryReset: c.HistoryReset, Replayed: replayed, Applied: c.AppliedPayload}
	if c.Kind == "enhancer_set" {
		e := s.Control.Enhancer
		r.Enhancer = &e
	}
	return r
}

// StageLightPatch is a partial light update (engine-neutral units).
type StageLightPatch struct {
	PositionM    *[3]float64 `json:"position_m,omitempty"`
	RotationXYZW *[4]float64 `json:"rotation_xyzw,omitempty"`
	AzimuthDeg   *float64    `json:"azimuth_deg,omitempty"`
	ElevationDeg *float64    `json:"elevation_deg,omitempty"`
	Kelvin       *float64    `json:"kelvin,omitempty"`
	TintRGB      *[3]float64 `json:"tint_rgb,omitempty"`
	Intensity    *float64    `json:"intensity,omitempty"`
	Enabled      *bool       `json:"enabled,omitempty"`
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

// directionQuat returns the glTF rotation whose local -Z points at the given
// azimuth (about +Y, 0 = -Z, 90 = +X... measured toward +X) and elevation
// (positive up). R = R_y(-az) * R_x(el) keeps roll at zero.
func directionQuat(azDeg, elDeg float64) [4]float64 {
	az, el := -azDeg*math.Pi/180/2, elDeg*math.Pi/180/2
	qy := [4]float64{0, math.Sin(az), 0, math.Cos(az)}
	qx := [4]float64{math.Sin(el), 0, 0, math.Cos(el)}
	return normalizeQuat(quatMul(qy, qx))
}

func quatMul(a, b [4]float64) [4]float64 {
	return [4]float64{
		a[3]*b[0] + a[0]*b[3] + a[1]*b[2] - a[2]*b[1],
		a[3]*b[1] - a[0]*b[2] + a[1]*b[3] + a[2]*b[0],
		a[3]*b[2] + a[0]*b[1] - a[1]*b[0] + a[2]*b[3],
		a[3]*b[3] - a[0]*b[0] - a[1]*b[1] - a[2]*b[2],
	}
}

func applyLightPatch(cur StageLightState, p StageLightPatch) (StageLightState, *StageError) {
	bad := func(field, msg string) *StageError {
		return stageFieldErr(http.StatusUnprocessableEntity, "INVALID_LIGHT_PATCH", "patch."+field, "%s", msg)
	}
	changed := false
	if p.PositionM != nil {
		for _, v := range p.PositionM {
			if !finite(v) {
				return cur, bad("position_m", "must be finite metres")
			}
		}
		cur.PositionM, changed = *p.PositionM, true
	}
	if p.RotationXYZW != nil && (p.AzimuthDeg != nil || p.ElevationDeg != nil) {
		return cur, bad("rotation_xyzw", "rotation_xyzw and azimuth/elevation are mutually exclusive")
	}
	if p.RotationXYZW != nil {
		q := *p.RotationXYZW
		n := 0.0
		for _, v := range q {
			if !finite(v) {
				return cur, bad("rotation_xyzw", "must be finite")
			}
			n += v * v
		}
		if math.Abs(math.Sqrt(n)-1) > 1e-3 {
			return cur, bad("rotation_xyzw", "must be a unit quaternion")
		}
		cur.RotationXYZW, changed = q, true
	}
	if p.AzimuthDeg != nil || p.ElevationDeg != nil {
		if p.AzimuthDeg == nil || p.ElevationDeg == nil {
			return cur, bad("azimuth_deg", "azimuth_deg and elevation_deg must be provided together")
		}
		if !finite(*p.AzimuthDeg) || *p.AzimuthDeg < -360 || *p.AzimuthDeg > 360 {
			return cur, bad("azimuth_deg", "must be finite within [-360, 360]")
		}
		if !finite(*p.ElevationDeg) || *p.ElevationDeg < -90 || *p.ElevationDeg > 90 {
			return cur, bad("elevation_deg", "must be finite within [-90, 90]")
		}
		cur.RotationXYZW, changed = directionQuat(*p.AzimuthDeg, *p.ElevationDeg), true
	}
	if p.Kelvin != nil {
		if !finite(*p.Kelvin) || *p.Kelvin < 1800 || *p.Kelvin > 12000 {
			return cur, bad("kelvin", "must be within [1800, 12000]")
		}
		cur.Kelvin, changed = *p.Kelvin, true
	}
	if p.TintRGB != nil {
		for _, v := range p.TintRGB {
			if !finiteUnit(v) {
				return cur, bad("tint_rgb", "must be linear Rec.709 within [0, 1]")
			}
		}
		cur.TintRGB, changed = *p.TintRGB, true
	}
	if p.Intensity != nil {
		if !finite(*p.Intensity) || *p.Intensity < 0 {
			return cur, bad("intensity", "must be a finite non-negative photometric value in the light's unit")
		}
		cur.Intensity, changed = *p.Intensity, true
	}
	if p.Enabled != nil {
		cur.Enabled, changed = *p.Enabled, true
	}
	if !changed {
		return cur, bad("$", "patch must change at least one field")
	}
	return cur, nil
}

// ControlLight applies a single-light patch through the RC adapter.
func (cp *StageControlPlane) ControlLight(ctx context.Context, auth Authority, projectID, sessionID, lightID string, patch StageLightPatch, idemKey string) (StageCommandResult, error) {
	if _, e := applyLightPatch(StageLightState{RotationXYZW: [4]float64{0, 0, 0, 1}}, patch); e != nil {
		return StageCommandResult{}, e
	}
	return cp.runCommand(ctx, auth, projectID, sessionID, "control_light", idemKey, map[string]any{"light_id": lightID, "patch": patch},
		func(s *StageSession, c *StageCommand) (StageRuntimeCommand, error) {
			cur, ok := s.Control.Lights[lightID]
			if !ok {
				return StageRuntimeCommand{}, stageFieldErr(http.StatusUnprocessableEntity, "UNKNOWN_LIGHT", "light_id", "light %q is not declared in the stage rig", lightID)
			}
			next, e := applyLightPatch(cur, patch)
			if e != nil {
				return StageRuntimeCommand{}, e
			}
			return StageRuntimeCommand{Lights: []StageLightCue{{FrameOffset: 0, Light: next}}}, nil
		},
		func(s *StageSession, c *StageCommand, rc StageRuntimeCommand) {
			for _, cue := range rc.Lights {
				s.Control.Lights[cue.Light.LightID] = cue.Light
			}
		})
}

// StageSequenceCue is one deterministic sequence step.
type StageSequenceCue struct {
	LightID     string          `json:"light_id"`
	FrameOffset int64           `json:"frame_offset"`
	Patch       StageLightPatch `json:"patch"`
}

// SequenceLights schedules deterministic multi-light cues; locked lights are
// guaranteed untouched.
func (cp *StageControlPlane) SequenceLights(ctx context.Context, auth Authority, projectID, sessionID string, cues []StageSequenceCue, lockLights []string, durationFrames int64, fps int, idemKey string) (StageCommandResult, error) {
	if fps == 0 {
		fps = 24
	}
	for i, cue := range cues {
		if _, e := applyLightPatch(StageLightState{RotationXYZW: [4]float64{0, 0, 0, 1}}, cue.Patch); e != nil {
			e.FieldPath = fmt.Sprintf("cues[%d].", i) + strings.TrimPrefix(e.FieldPath, "patch.")
			return StageCommandResult{}, e
		}
	}
	return cp.runCommand(ctx, auth, projectID, sessionID, "sequence_lights", idemKey, map[string]any{"cues": cues, "lock_lights": lockLights, "duration_frames": durationFrames, "fps": fps},
		func(s *StageSession, c *StageCommand) (StageRuntimeCommand, error) {
			if fps < 1 || fps > 120 {
				return StageRuntimeCommand{}, stageFieldErr(http.StatusUnprocessableEntity, "INVALID_SEQUENCE", "fps", "fps must be within 1..120")
			}
			if durationFrames < 1 || durationFrames > 24*60*60 {
				return StageRuntimeCommand{}, stageFieldErr(http.StatusUnprocessableEntity, "INVALID_SEQUENCE", "duration_frames", "duration_frames must be within 1..86400")
			}
			if len(cues) == 0 || len(cues) > 512 {
				return StageRuntimeCommand{}, stageFieldErr(http.StatusUnprocessableEntity, "INVALID_SEQUENCE", "cues", "1..512 cues required")
			}
			locked := map[string]bool{}
			for i, id := range lockLights {
				if _, ok := s.Control.Lights[id]; !ok {
					return StageRuntimeCommand{}, stageFieldErr(http.StatusUnprocessableEntity, "UNKNOWN_LIGHT", fmt.Sprintf("lock_lights[%d]", i), "light %q is not declared", id)
				}
				locked[id] = true
			}
			state := map[string]StageLightState{}
			for k, v := range s.Control.Lights {
				state[k] = v
			}
			out := StageRuntimeCommand{LockLights: lockLights, DurationFrames: durationFrames, FPS: fps}
			for i, cue := range cues {
				field := fmt.Sprintf("cues[%d]", i)
				cur, ok := state[cue.LightID]
				if !ok {
					return StageRuntimeCommand{}, stageFieldErr(http.StatusUnprocessableEntity, "UNKNOWN_LIGHT", field+".light_id", "light %q is not declared", cue.LightID)
				}
				if locked[cue.LightID] {
					return StageRuntimeCommand{}, stageFieldErr(http.StatusUnprocessableEntity, "LIGHT_LOCKED", field+".light_id", "light %q is locked", cue.LightID)
				}
				if cue.FrameOffset < 0 || cue.FrameOffset >= durationFrames {
					return StageRuntimeCommand{}, stageFieldErr(http.StatusUnprocessableEntity, "INVALID_SEQUENCE", field+".frame_offset", "frame_offset must be within [0, duration_frames)")
				}
				if i > 0 && cue.FrameOffset < cues[i-1].FrameOffset {
					return StageRuntimeCommand{}, stageFieldErr(http.StatusUnprocessableEntity, "INVALID_SEQUENCE", field+".frame_offset", "cues must be ordered by frame_offset")
				}
				next, e := applyLightPatch(cur, cue.Patch)
				if e != nil {
					e.FieldPath = field + "." + strings.TrimPrefix(e.FieldPath, "patch.")
					return StageRuntimeCommand{}, e
				}
				state[cue.LightID] = next
				out.Lights = append(out.Lights, StageLightCue{FrameOffset: cue.FrameOffset, Light: next})
			}
			return out, nil
		},
		func(s *StageSession, c *StageCommand, rc StageRuntimeCommand) {
			for _, cue := range rc.Lights {
				s.Control.Lights[cue.Light.LightID] = cue.Light
			}
		})
}

// SetCamera switches to a preset or explicit metric pose. A cut always
// requests history_reset=1 for the frame bus.
func (cp *StageControlPlane) SetCamera(ctx context.Context, auth Authority, projectID, sessionID, cameraID string, pose *StageCameraState, transition, idemKey string) (StageCommandResult, error) {
	if transition == "" {
		transition = "cut"
	}
	if pose != nil {
		if e := validateCameraPose(*pose); e != nil {
			return StageCommandResult{}, e
		}
	}
	return cp.runCommand(ctx, auth, projectID, sessionID, "set_camera", idemKey, map[string]any{"camera_id": cameraID, "pose_m": pose, "transition": transition},
		func(s *StageSession, c *StageCommand) (StageRuntimeCommand, error) {
			if transition != "cut" && transition != "spline" {
				return StageRuntimeCommand{}, stageFieldErr(http.StatusUnprocessableEntity, "INVALID_CAMERA", "transition", "transition must be cut|spline")
			}
			if (cameraID == "") == (pose == nil) {
				return StageRuntimeCommand{}, stageFieldErr(http.StatusUnprocessableEntity, "INVALID_CAMERA", "camera_id", "exactly one of camera_id or pose_m is required")
			}
			var target StageCameraState
			if cameraID != "" {
				cam, ok := s.Control.Cameras[cameraID]
				if !ok {
					return StageRuntimeCommand{}, stageFieldErr(http.StatusUnprocessableEntity, "UNKNOWN_CAMERA", "camera_id", "camera %q is not declared", cameraID)
				}
				target = cam
			} else {
				target = *pose
				if e := validateCameraPose(target); e != nil {
					return StageRuntimeCommand{}, e
				}
			}
			return StageRuntimeCommand{Camera: &target, Transition: transition, HistoryReset: transition == "cut"}, nil
		},
		func(s *StageSession, c *StageCommand, rc StageRuntimeCommand) {
			if rc.Camera != nil {
				s.Control.Camera = *rc.Camera
			}
		})
}

func validateCameraPose(c StageCameraState) *StageError {
	bad := func(field, msg string) *StageError {
		return stageFieldErr(http.StatusUnprocessableEntity, "INVALID_CAMERA", "pose_m."+field, "%s", msg)
	}
	for _, v := range c.PositionM {
		if !finite(v) {
			return bad("position_m", "must be finite metres")
		}
	}
	n := 0.0
	for _, v := range c.RotationXYZW {
		if !finite(v) {
			return bad("rotation_xyzw", "must be finite")
		}
		n += v * v
	}
	if math.Abs(math.Sqrt(n)-1) > 1e-3 {
		return bad("rotation_xyzw", "must be a unit quaternion")
	}
	for name, v := range map[string]float64{"sensor_width_mm": c.SensorWidthMM, "sensor_height_mm": c.SensorHeightMM, "focal_length_mm": c.FocalLengthMM, "clip_near_m": c.ClipNearM, "clip_far_m": c.ClipFarM} {
		if !finite(v) || v <= 0 {
			return bad(name, "must be a finite positive number")
		}
	}
	if c.ClipFarM <= c.ClipNearM {
		return bad("clip_far_m", "must exceed clip_near_m")
	}
	return nil
}

// SetEnhancer applies an enhancer spec under optimistic concurrency.
func (cp *StageControlPlane) SetEnhancer(ctx context.Context, auth Authority, projectID, sessionID string, spec EnhancerSpec, expectedRevision *int64, idemKey string) (StageCommandResult, error) {
	if e := spec.Validate("spec"); e != nil {
		return StageCommandResult{}, e
	}
	return cp.runCommand(ctx, auth, projectID, sessionID, "enhancer_set", idemKey, map[string]any{"spec": spec, "expected_revision": expectedRevision},
		func(s *StageSession, c *StageCommand) (StageRuntimeCommand, error) {
			es := &s.Control.Enhancer
			if s.EnhancerRevision > 0 && expectedRevision == nil {
				return StageRuntimeCommand{}, stageFieldErr(http.StatusConflict, "EXPECTED_REVISION_REQUIRED", "expected_revision", "expected_revision is required once revision %d exists", s.EnhancerRevision)
			}
			if expectedRevision != nil && *expectedRevision != s.EnhancerRevision {
				return StageRuntimeCommand{}, errStageRevision
			}
			if spec.Transport == "e2" {
				return StageRuntimeCommand{}, stageFieldErr(http.StatusUnprocessableEntity, "ENHANCER_TRANSPORT_UNSUPPORTED", "spec.transport", "e2 is %s; supported transports are %v", StageE2Status, es.Capabilities.SupportedTransports)
			}
			if spec.Transport != "" && !containsString(es.Capabilities.SupportedTransports, spec.Transport) {
				return StageRuntimeCommand{}, stageFieldErr(http.StatusUnprocessableEntity, "ENHANCER_TRANSPORT_UNSUPPORTED", "spec.transport", "transport %s not in negotiated %v", spec.Transport, es.Capabilities.SupportedTransports)
			}
			if spec.Mode != "off" && !es.Capabilities.Available {
				return StageRuntimeCommand{}, stageErr(http.StatusConflict, "ENHANCER_UNAVAILABLE", "real-time DLSS 5 is unavailable on this runtime (%s); the session continues in E0", es.Capabilities.UnavailableReason)
			}
			recover := false
			if es.Fallback.Active && spec.Mode != "off" {
				if cp.now().Before(es.Fallback.CooldownUntil) {
					return StageRuntimeCommand{}, stageErr(http.StatusConflict, "ENHANCER_COOLDOWN", "enhancer fell back (%s); re-enable allowed after %s", es.Fallback.Reason, es.Fallback.CooldownUntil.Format(time.RFC3339))
				}
				recover = true
				es.WorkerGeneration++
				es.Fallback.RecoverIssued = true
			}
			s.EnhancerRevision++
			es.Revision = s.EnhancerRevision
			es.Spec = spec
			effective := spec
			if effective.Transport == "" {
				effective.Transport = es.Capabilities.ActiveTransport
			}
			return StageRuntimeCommand{Enhancer: &effective, WorkerGeneration: es.WorkerGeneration, Recover: recover, HistoryReset: recover}, nil
		},
		func(s *StageSession, c *StageCommand, rc StageRuntimeCommand) {
			es := &s.Control.Enhancer
			es.AppliedRevision = es.Revision
			if rc.Recover {
				// Recovery switches back only once the runtime confirms a
				// successful smoke at a frame boundary (enhancer.recovered).
				return
			}
			if rc.Enhancer.Mode == "off" {
				es.Fallback.RecoverIssued = false
			}
			if !es.Fallback.Active || rc.Enhancer.Mode == "off" {
				es.ActiveMode = rc.Enhancer.Mode
			}
		})
}

func containsString(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// TransferDirector moves the exclusive director seat; seat_generation bumps so
// existing DataChannels lose authority immediately.
func (cp *StageControlPlane) TransferDirector(ctx context.Context, auth Authority, projectID, sessionID, toUserID, idemKey string) (StageSeat, error) {
	if err := cp.authorize(ctx, auth, projectID, true); err != nil {
		return StageSeat{}, err
	}
	if e := validStageKey("to_user_id", toUserID); e != nil {
		return StageSeat{}, e
	}
	digest, _, err := canonicalDigest(map[string]any{"kind": "seat_transfer", "to": toUserID})
	if err != nil {
		return StageSeat{}, err
	}
	s, _, _, err := cp.Store.AppendCommand(ctx, auth.OrganizationID, projectID, sessionID, StageCommand{Kind: "seat_transfer", IdempotencyKey: idemKey, RequestDigest: digest}, func(s *StageSession, c *StageCommand) error {
		if err := requireStreaming(s); err != nil {
			return err
		}
		if s.Control.Seat.DirectorUserID != auth.UserID {
			return errStageSeatRequired
		}
		now := cp.now()
		frame := s.Control.LastFrameID
		s.SeatGeneration++
		s.Control.Seat = StageSeat{DirectorUserID: toUserID, Generation: s.SeatGeneration}
		s.LastActivityAt = now
		c.Status, c.AppliedFrameID, c.AppliedAt = "applied", &frame, &now
		c.Payload, _ = json.Marshal(map[string]any{"to_user_id": toUserID, "seat_generation": s.SeatGeneration})
		c.AppliedPayload = c.Payload
		return nil
	})
	if err != nil {
		return StageSeat{}, err
	}
	cp.splitMu.Lock()
	for k := range cp.splitPending {
		if strings.HasPrefix(k, sessionID+"/") {
			delete(cp.splitPending, k)
		}
	}
	cp.splitMu.Unlock()
	// The runtime enforces DataChannel authority: hand it the same seat_generation. A retry with
	// the same idempotency key (e.g. after this call failed) replays the command and pushes again.
	if cp.target(s).Runtime != nil {
		if err := cp.target(s).Runtime.TransferSeat(ctx, sessionID, s.Control.Seat.DirectorUserID, s.Control.Seat.Generation); err != nil {
			return s.Control.Seat, stageErr(http.StatusServiceUnavailable, "RUNTIME_UNAVAILABLE", "seat recorded; runtime not yet updated, retry with the same idempotency_key")
		}
	}
	return s.Control.Seat, nil
}

// SplitX validates one DataChannel split_x message. It never writes the
// database; accepted values are coalesced and flushed at <= 60 Hz.
func (cp *StageControlPlane) SplitX(ctx context.Context, orgID, projectID, sessionID, userID string, seatGeneration, seq int64, x float64) error {
	if !finiteUnit(x) {
		return stageFieldErr(http.StatusUnprocessableEntity, "INVALID_SPLIT_X", "x", "split_x must be a finite number within [0, 1]")
	}
	s, err := cp.Store.GetSession(ctx, orgID, projectID, sessionID)
	if err != nil {
		return err
	}
	if err := requireStreaming(&s); err != nil {
		return err
	}
	if s.Control.Seat.DirectorUserID != userID || s.Control.Seat.Generation != seatGeneration {
		return errStageSeatRequired
	}
	key := fmt.Sprintf("%s/%d", sessionID, seatGeneration)
	cp.splitMu.Lock()
	defer cp.splitMu.Unlock()
	if cp.splitSeq == nil {
		cp.splitSeq = map[string]int64{}
		cp.splitPending = map[string]pendingSplit{}
	}
	if seq <= cp.splitSeq[key] {
		return stageFieldErr(http.StatusConflict, "SPLIT_SEQ_REPLAY", "seq", "seq %d is not greater than %d", seq, cp.splitSeq[key])
	}
	cp.splitSeq[key] = seq
	cp.splitPending[key] = pendingSplit{generation: s.Generation, seatGeneration: seatGeneration, seq: seq, x: x}
	return nil
}

// FlushSplitX pushes the latest coalesced split_x per session to the runtime.
// Values are re-validated against the live seat before sending.
func (cp *StageControlPlane) FlushSplitX(ctx context.Context) int {
	cp.splitMu.Lock()
	pending := cp.splitPending
	cp.splitPending = map[string]pendingSplit{}
	cp.splitMu.Unlock()
	sent := 0
	for key, p := range pending {
		sessionID := key[:strings.LastIndex(key, "/")]
		s, err := cp.Store.LoadSession(ctx, sessionID)
		if err != nil || s.State != StageStreaming || s.Generation != p.generation || s.Control.Seat.Generation != p.seatGeneration || cp.target(s).Runtime == nil {
			continue
		}
		if cp.target(s).Runtime.SetSplitX(ctx, p.generation, p.seatGeneration, p.seq, p.x) == nil {
			sent++
		}
	}
	return sent
}

// ProjectStagePackageLoader resolves set revisions through the Project and
// Artifact services; bytes are downloaded lazily and hash-checked by the
// validator. Artifact storage has no symlinks; paths are matched exactly.
type ProjectStagePackageLoader struct {
	Projects  ProjectClient
	Artifacts ArtifactClient
}

const stageRigRelPath = "rig/stage_rig.json"

func (l ProjectStagePackageLoader) Load(ctx context.Context, auth Authority, projectID, setRevisionID string) (StagePackageSource, string, error) {
	if l.Projects == nil || l.Artifacts == nil {
		return nil, "", stageErr(http.StatusServiceUnavailable, "DEPENDENCY_UNAVAILABLE", "set package services unavailable")
	}
	opened, err := l.Projects.Open(ctx, auth, projectID, setRevisionID, false)
	if err != nil {
		return nil, "", err
	}
	prefix := ""
	found := false
	for _, f := range opened.Manifest.Files {
		if f.Path == stageRigRelPath || strings.HasSuffix(f.Path, "/"+stageRigRelPath) {
			if found {
				return nil, "", &StageRigError{FieldPath: "rig_path", Reason: "multiple stage_rig.json files in revision"}
			}
			prefix = strings.TrimSuffix(f.Path, stageRigRelPath)
			found = true
		}
	}
	if !found {
		return nil, "", &StageRigError{FieldPath: "rig_path", Reason: "set revision has no rig/stage_rig.json"}
	}
	files := map[string]ProjectFile{}
	for _, f := range opened.Manifest.Files {
		if strings.HasPrefix(f.Path, prefix) {
			files[strings.TrimPrefix(f.Path, prefix)] = f
		}
	}
	return &artifactPackageSource{ctx: ctx, auth: auth, projectID: projectID, revisionID: setRevisionID, artifacts: l.Artifacts, files: files}, stageRigRelPath, nil
}

type artifactPackageSource struct {
	ctx        context.Context
	auth       Authority
	projectID  string
	revisionID string
	artifacts  ArtifactClient
	files      map[string]ProjectFile
}

func (a *artifactPackageSource) Lstat(rel string) (int64, bool, error) {
	f, ok := a.files[rel]
	if !ok {
		return 0, false, errNotFound
	}
	meta, err := a.artifacts.GetMetadata(a.ctx, a.auth, f.ContentRef, a.projectID, a.revisionID)
	if err != nil {
		return 0, false, err
	}
	return meta.Size, false, nil
}

func (a *artifactPackageSource) Open(rel string) (io.ReadCloser, error) {
	f, ok := a.files[rel]
	if !ok {
		return nil, errNotFound
	}
	var buf bytes.Buffer
	if _, err := a.artifacts.DownloadContent(a.ctx, a.auth, f.ContentRef, a.projectID, a.revisionID, &buf, maxSceneGLBBytes); err != nil {
		return nil, err
	}
	return io.NopCloser(&buf), nil
}
