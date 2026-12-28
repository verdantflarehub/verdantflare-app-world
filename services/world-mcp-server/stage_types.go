package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"time"
)

// Stage session states (design §5.1, migration 0030).
const (
	StageQueued    = "queued"
	StageCooking   = "cooking"
	StageAcquiring = "acquiring"
	StageStreaming = "streaming"
	StageSealing   = "sealing"
	StageClosed    = "closed"
	StageFailed    = "failed"
)

// Sealing reasons. Voluntary reasons end in closed; involuntary in failed.
const (
	SealUserClose        = "user_close"
	SealIdleTimeout      = "idle_timeout"
	SealLeaseExpired     = "lease_expired"
	SealBindDeadline     = "unbound_bind_deadline"
	SealGPUMismatch      = "gpu_uuid_mismatch"
	SealRuntimeExited    = "runtime_exited"
	SealProtocolMismatch = "runtime_protocol_mismatch"
	SealWarmRejected     = "warm_rejected"
	SealLeaseRejected    = "lease_rejected"
)

func sealingIsVoluntary(reason string) bool {
	return reason == SealUserClose || reason == SealIdleTimeout
}

const (
	StageRuntimeProtocol = "stage-runtime/v1"
	StageE2Status        = "reserved_pending_wine_upgrade"
	StageNGXRuntime      = "310.9.16.0"
	StagePreset          = "honest_tench"
	DefaultStageSlot     = "world-stage-ue5"
	DefaultIdleTimeout   = 300 * time.Second
	UnboundBindDeadline  = 60 * time.Second
	SealSettleDeadline   = 60 * time.Second
	FallbackCooldown     = 10 * time.Second
)

// stageAllowedTransitions mirrors studio.world_stage_transition() exactly.
var stageAllowedTransitions = map[string]map[string]bool{
	StageQueued:    {StageCooking: true, StageAcquiring: true, StageSealing: true, StageFailed: true},
	StageCooking:   {StageAcquiring: true, StageSealing: true, StageFailed: true},
	StageAcquiring: {StageStreaming: true, StageSealing: true},
	StageStreaming: {StageSealing: true},
	StageSealing:   {StageClosed: true, StageFailed: true},
}

func stageTerminal(state string) bool { return state == StageClosed || state == StageFailed }

// StageError is the control-plane error envelope (HTTP status + stable code).
type StageError struct {
	Occupancy  any    `json:"occupancy,omitempty"`
	HTTPStatus int    `json:"-"`
	Code       string `json:"code"`
	Message    string `json:"message"`
	FieldPath  string `json:"field_path,omitempty"`
}

func (e *StageError) Error() string {
	if e.FieldPath != "" {
		return e.Code + ": " + e.FieldPath + ": " + e.Message
	}
	return e.Code + ": " + e.Message
}

func stageErr(status int, code, format string, args ...any) *StageError {
	return &StageError{HTTPStatus: status, Code: code, Message: fmt.Sprintf(format, args...)}
}

func stageFieldErr(status int, code, field, format string, args ...any) *StageError {
	return &StageError{HTTPStatus: status, Code: code, FieldPath: field, Message: fmt.Sprintf(format, args...)}
}

var (
	errStageNotFound       = stageErr(http.StatusNotFound, "NOT_FOUND", "stage session not found")
	errStageIdemConflict   = stageErr(http.StatusConflict, "IDEMPOTENCY_CONFLICT", "idempotency key reused with different parameters")
	errStageRuntimeBusy    = stageErr(http.StatusConflict, "STAGE_RUNTIME_BUSY", "all configured stage slots are occupied")
	errStageClosing        = stageErr(http.StatusConflict, "STAGE_SESSION_CLOSING", "stage session is sealing; new commands are refused")
	errStageClosed         = stageErr(http.StatusConflict, "STAGE_SESSION_CLOSED", "stage session is closed")
	errStageNotStreaming   = stageErr(http.StatusConflict, "STAGE_NOT_STREAMING", "stage session is not streaming yet")
	errStageRevision       = stageErr(http.StatusConflict, "ENHANCER_REVISION_CONFLICT", "expected_revision does not match the current enhancer revision")
	errStageSeatRequired   = stageErr(http.StatusForbidden, "DIRECTOR_SEAT_REQUIRED", "only the current director seat may perform this operation")
	errStageStaleGen       = stageErr(http.StatusConflict, "STALE_GENERATION", "receipt or command belongs to a superseded generation")
	errStageInvalidStorage = errors.New("stage store invariant violated")
)

// asStageError normalizes any error into a *StageError for transports.
func asStageError(err error) *StageError {
	if err == nil {
		return nil
	}
	var se *StageError
	if errors.As(err, &se) {
		return se
	}
	var re *StageRigError
	if errors.As(err, &re) {
		return re.StageError()
	}
	switch {
	case errors.Is(err, errForbidden), errors.Is(err, errNotFound):
		// Cross-organization or unauthorized project: uniform invisibility.
		return stageErr(http.StatusNotFound, "NOT_FOUND", "resource not found")
	case errors.Is(err, errInvalid):
		return stageErr(http.StatusBadRequest, "INVALID_ARGUMENT", "invalid argument")
	}
	return stageErr(http.StatusServiceUnavailable, "DEPENDENCY_UNAVAILABLE", "stage dependency unavailable")
}

// EnhancerSpec is the requested neural enhancer specification.
type EnhancerSpec struct {
	Mode           string  `json:"mode"`
	Passes         int     `json:"passes"`
	Intensity      float64 `json:"intensity"`
	LocalTone      float64 `json:"local_tone"`
	LocalStructure float64 `json:"local_structure"`
	SplitX         float64 `json:"split_x"`
	Transport      string  `json:"transport,omitempty"`
}

func DefaultEnhancerSpec() EnhancerSpec {
	return EnhancerSpec{Mode: "off", Passes: 1, Intensity: 1, LocalTone: 0, LocalStructure: 0, SplitX: 0.5}
}

func finiteUnit(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= 1 }

// Validate enforces mode/passes/knob/split_x bounds.
func (s EnhancerSpec) Validate(field string) *StageError {
	switch s.Mode {
	case "off", "on", "split":
	default:
		return stageFieldErr(http.StatusUnprocessableEntity, "INVALID_ENHANCER_SPEC", field+".mode", "mode must be off|on|split")
	}
	if s.Passes != 1 && s.Passes != 2 {
		return stageFieldErr(http.StatusUnprocessableEntity, "INVALID_ENHANCER_SPEC", field+".passes", "passes must be 1 or 2")
	}
	for name, v := range map[string]float64{"intensity": s.Intensity, "local_tone": s.LocalTone, "local_structure": s.LocalStructure, "split_x": s.SplitX} {
		if !finiteUnit(v) {
			return stageFieldErr(http.StatusUnprocessableEntity, "INVALID_ENHANCER_SPEC", field+"."+name, "%s must be a finite number within [0, 1]", name)
		}
	}
	switch s.Transport {
	case "", "e0", "e1", "e2":
	default:
		return stageFieldErr(http.StatusUnprocessableEntity, "INVALID_ENHANCER_SPEC", field+".transport", "transport must be e0|e1|e2")
	}
	return nil
}

// EnhancerFallback records the last automatic bypass.
type EnhancerFallback struct {
	Active        bool      `json:"active"`
	Reason        string    `json:"reason,omitempty"`
	FrameID       int64     `json:"frame_id,omitempty"`
	FromMode      string    `json:"from_mode,omitempty"`
	At            time.Time `json:"at,omitempty"`
	CooldownUntil time.Time `json:"cooldown_until,omitempty"`
	Count         int       `json:"count"`
	RecoverIssued bool      `json:"recover_issued,omitempty"`
}

// EnhancerCapabilities is the honest hardware negotiation result.
type EnhancerCapabilities struct {
	Available           bool     `json:"available"`
	ActiveTransport     string   `json:"active_transport"`
	SupportedTransports []string `json:"supported_transports"`
	E2Status            string   `json:"e2_status"`
	RuntimeVersion      string   `json:"runtime_version"`
	Preset              string   `json:"preset"`
	UnavailableReason   string   `json:"unavailable_reason,omitempty"`
}

// EnhancerState is persisted inside the session control document.
type EnhancerState struct {
	Spec             EnhancerSpec         `json:"spec"`
	Revision         int64                `json:"revision"`
	ActiveMode       string               `json:"active_mode"`
	AppliedRevision  int64                `json:"applied_revision"`
	WorkerGeneration int64                `json:"worker_generation"`
	Capabilities     EnhancerCapabilities `json:"capabilities"`
	Fallback         EnhancerFallback     `json:"fallback"`
}

// StageSeat tracks the exclusive director seat.
type StageSeat struct {
	DirectorUserID string `json:"director_user_id"`
	Generation     int64  `json:"seat_generation"`
}

// StageLightState is the live (applied) state of one light, metric/photometric.
type StageLightState struct {
	LightID      string     `json:"light_id"`
	Kind         string     `json:"kind"`
	PositionM    [3]float64 `json:"position_m"`
	RotationXYZW [4]float64 `json:"rotation_xyzw"`
	Unit         string     `json:"intensity_unit"`
	Intensity    float64    `json:"intensity"`
	Kelvin       float64    `json:"kelvin"`
	TintRGB      [3]float64 `json:"tint_rgb"`
	Enabled      bool       `json:"enabled"`
}

// StageCameraState is the live camera.
type StageCameraState struct {
	CameraID       string     `json:"camera_id,omitempty"`
	PositionM      [3]float64 `json:"position_m"`
	RotationXYZW   [4]float64 `json:"rotation_xyzw"`
	SensorWidthMM  float64    `json:"sensor_width_mm"`
	SensorHeightMM float64    `json:"sensor_height_mm"`
	FocalLengthMM  float64    `json:"focal_length_mm"`
	ClipNearM      float64    `json:"clip_near_m"`
	ClipFarM       float64    `json:"clip_far_m"`
}

// StageIntent records an outstanding external side effect so that restarts
// resume with the original idempotency key and body instead of re-issuing.
type StageIntent struct {
	Op             string    `json:"op"`
	IdempotencyKey string    `json:"idempotency_key"`
	ExpectedVer    int64     `json:"expected_version,omitempty"`
	IssuedAt       time.Time `json:"issued_at"`
}

// StageReclaimProgress tracks the sealing pipeline.
type StageReclaimProgress struct {
	ReclaimRequested bool      `json:"reclaim_requested"`
	ScaledToZero     bool      `json:"scaled_to_zero"`
	WorkerSettled    bool      `json:"worker_settled"`
	PodGone          bool      `json:"pod_gone"`
	ReleaseAttempts  int       `json:"release_attempts"`
	LastError        string    `json:"last_error,omitempty"`
	Overdue          bool      `json:"overdue"`
	LastAttemptAt    time.Time `json:"last_attempt_at,omitempty"`
}

// StageControl is the JSON control document persisted with each session.
type StageControl struct {
	AssetHint         string                      `json:"asset_hint,omitempty"`
	CandidateGPUUUIDs []string                    `json:"candidate_gpu_uuids,omitempty"`
	WaitingGPU        bool                        `json:"waiting_gpu,omitempty"`
	Collision         json.RawMessage             `json:"collision,omitempty"`
	Rig               StageRigSummary             `json:"rig"`
	Enhancer          EnhancerState               `json:"enhancer"`
	Seat              StageSeat                   `json:"seat"`
	Lights            map[string]StageLightState  `json:"lights"`
	Camera            StageCameraState            `json:"camera"`
	Cameras           map[string]StageCameraState `json:"cameras"`
	Intent            *StageIntent                `json:"intent,omitempty"`
	Warmed            bool                        `json:"warmed"`
	WarmedAt          time.Time                   `json:"warmed_at,omitempty"`
	LeaseExpiresAt    string                      `json:"lease_expires_at,omitempty"`
	LastHeartbeatAt   time.Time                   `json:"last_heartbeat_at,omitempty"`
	HeartbeatSeq      int64                       `json:"heartbeat_seq"`
	EventCursor       int64                       `json:"event_cursor"`
	CookJob           string                      `json:"cook_job,omitempty"`
	CookCacheKey      string                      `json:"cook_cache_key,omitempty"`
	CookManifest      string                      `json:"cook_manifest_sha256,omitempty"`
	Reclaim           StageReclaimProgress        `json:"reclaim"`
	NodeUID           string                      `json:"node_uid,omitempty"`
	RuntimeImage      string                      `json:"runtime_image_digest,omitempty"`
	RTCConfig         map[string]any              `json:"rtc_config,omitempty"`
	LastFrameID       int64                       `json:"last_frame_id"`

	// Hold is set while the stage is kept warm under an exclusive card hold.
	Hold *StageHold `json:"hold,omitempty"`
	// BudgetMiB is the task-lease budget chosen at open (ceil(peak x 1.2) or fallback).
	BudgetMiB int64 `json:"budget_mib,omitempty"`
}

// StageRigSummary is the subset of the validated rig persisted for commands
// and Take Log provenance.
type StageRigSummary struct {
	RigSHA256      string           `json:"rig_sha256"`
	SceneGLBSHA256 string           `json:"scene_glb_sha256"`
	ManualEV100    float64          `json:"manual_ev100"`
	ViewTransform  string           `json:"view_transform"`
	WorkingSpace   string           `json:"working_space"`
	Lights         []StageRigLight  `json:"lights"`
	Cameras        []StageRigCamera `json:"cameras"`
}

// StageSession is the authoritative persisted stage session row.
type StageSession struct {
	dual               bool            // allocation hint only
	OrganizationID     string          `json:"organization_id"`
	ProjectID          string          `json:"project_id"`
	SessionID          string          `json:"session_id"`
	SetRevisionID      string          `json:"set_revision_id"`
	IdempotencyKey     string          `json:"idempotency_key"`
	InputDigest        string          `json:"input_digest"`
	RequestedBy        string          `json:"requested_by"`
	RuntimeSlot        string          `json:"runtime_slot"`
	State              string          `json:"state"`
	Generation         int64           `json:"generation"`
	RunNonce           string          `json:"run_nonce"`
	ResourcesAllocated bool            `json:"resources_allocated"`
	NeverAllocated     bool            `json:"never_allocated"`
	LeaseID            string          `json:"lease_id,omitempty"`
	FencingToken       int64           `json:"fencing_token,omitempty"`
	LeaseVersion       int64           `json:"lease_version,omitempty"`
	LeaseState         string          `json:"lease_state,omitempty"`
	GPUUUIDs           []string        `json:"gpu_uuids"`
	LeaseGrantedAt     *time.Time      `json:"lease_granted_at,omitempty"`
	BoundAt            *time.Time      `json:"bound_at,omitempty"`
	PodUID             string          `json:"pod_uid,omitempty"`
	ContainerID        string          `json:"container_id,omitempty"`
	BootID             string          `json:"boot_id,omitempty"`
	CommandSeq         int64           `json:"command_seq"`
	EnhancerRevision   int64           `json:"enhancer_revision"`
	SeatGeneration     int64           `json:"seat_generation"`
	IdleTimeoutSec     int             `json:"idle_timeout_sec"`
	LastActivityAt     time.Time       `json:"last_activity_at"`
	SealingReason      string          `json:"sealing_reason,omitempty"`
	SealingStartedAt   *time.Time      `json:"sealing_started_at,omitempty"`
	FailureReason      string          `json:"failure_reason,omitempty"`
	CleanupReceipt     json.RawMessage `json:"cleanup_receipt,omitempty"`
	Control            StageControl    `json:"control"`
	CreatedAt          time.Time       `json:"created_at"`
	UpdatedAt          time.Time       `json:"updated_at"`
}

// clone deep-copies the session (control document via JSON round trip).
func (s StageSession) clone() StageSession {
	out := s
	out.GPUUUIDs = append([]string{}, s.GPUUUIDs...)
	if s.CleanupReceipt != nil {
		out.CleanupReceipt = append(json.RawMessage(nil), s.CleanupReceipt...)
	}
	copyTime := func(t *time.Time) *time.Time {
		if t == nil {
			return nil
		}
		v := *t
		return &v
	}
	out.LeaseGrantedAt = copyTime(s.LeaseGrantedAt)
	out.BoundAt = copyTime(s.BoundAt)
	out.SealingStartedAt = copyTime(s.SealingStartedAt)
	raw, _ := json.Marshal(s.Control)
	out.Control = StageControl{}
	_ = json.Unmarshal(raw, &out.Control)
	return out
}

// validateStageUpdate mirrors studio.world_stage_transition() for the memory
// store and as a pre-flight check before any SQL UPDATE.
func validateStageUpdate(old, next StageSession) error {
	if stageTerminal(old.State) {
		return fmt.Errorf("%w: terminal stage session is immutable", errStageInvalidStorage)
	}
	if old.OrganizationID != next.OrganizationID || old.ProjectID != next.ProjectID || old.SessionID != next.SessionID ||
		old.SetRevisionID != next.SetRevisionID || old.IdempotencyKey != next.IdempotencyKey || old.InputDigest != next.InputDigest ||
		old.RuntimeSlot != next.RuntimeSlot || old.RunNonce != next.RunNonce || old.RequestedBy != next.RequestedBy {
		return fmt.Errorf("%w: identity is immutable", errStageInvalidStorage)
	}
	if next.Generation < old.Generation || next.CommandSeq < old.CommandSeq || next.EnhancerRevision < old.EnhancerRevision || next.SeatGeneration < old.SeatGeneration {
		return fmt.Errorf("%w: counters are monotonic", errStageInvalidStorage)
	}
	if old.ResourcesAllocated && !next.ResourcesAllocated {
		return fmt.Errorf("%w: allocation cannot be forgotten", errStageInvalidStorage)
	}
	if next.NeverAllocated && next.ResourcesAllocated {
		return fmt.Errorf("%w: never-allocated contradicts allocation", errStageInvalidStorage)
	}
	if old.LeaseID != "" && next.LeaseID != old.LeaseID {
		return fmt.Errorf("%w: lease identity is write-once", errStageInvalidStorage)
	}
	if old.PodUID != "" && (next.PodUID != old.PodUID || next.ContainerID != old.ContainerID || next.BootID != old.BootID) {
		return fmt.Errorf("%w: bind target is write-once", errStageInvalidStorage)
	}
	if old.LeaseGrantedAt != nil && (next.LeaseGrantedAt == nil || !next.LeaseGrantedAt.Equal(*old.LeaseGrantedAt)) {
		return fmt.Errorf("%w: first grant time is immutable", errStageInvalidStorage)
	}
	if next.State != old.State && !stageAllowedTransitions[old.State][next.State] {
		return fmt.Errorf("%w: invalid stage transition %s -> %s", errStageInvalidStorage, old.State, next.State)
	}
	if next.State == StageFailed && (old.State == StageQueued || old.State == StageCooking) && (next.ResourcesAllocated || !next.NeverAllocated) {
		return fmt.Errorf("%w: allocated session must seal before failing", errStageInvalidStorage)
	}
	if stageTerminal(next.State) {
		if next.ResourcesAllocated && len(next.CleanupReceipt) == 0 {
			return fmt.Errorf("%w: terminal session requires cleanup receipt", errStageInvalidStorage)
		}
		if !next.ResourcesAllocated && !next.NeverAllocated && len(next.CleanupReceipt) == 0 {
			return fmt.Errorf("%w: terminal session requires never-allocated marker", errStageInvalidStorage)
		}
	}
	if (next.State == StageAcquiring || next.State == StageStreaming) && !next.ResourcesAllocated {
		return fmt.Errorf("%w: acquiring requires allocation marker", errStageInvalidStorage)
	}
	if next.State == StageStreaming && (next.LeaseID == "" || next.FencingToken <= 0 || next.BoundAt == nil || next.PodUID == "" || next.ContainerID == "" || next.BootID == "" || len(next.GPUUUIDs) == 0) {
		return fmt.Errorf("%w: streaming requires a bound lease", errStageInvalidStorage)
	}
	if next.State == StageSealing && (next.SealingStartedAt == nil || next.SealingReason == "") {
		return fmt.Errorf("%w: sealing requires fence time and reason", errStageInvalidStorage)
	}
	if old.State == StageSealing && (next.SealingStartedAt == nil || !next.SealingStartedAt.Equal(*old.SealingStartedAt)) {
		return fmt.Errorf("%w: sealing fence time is immutable", errStageInvalidStorage)
	}
	return nil
}

// StageCommand is one entry in the append-only command log.
type StageCommand struct {
	OrganizationID string          `json:"organization_id"`
	ProjectID      string          `json:"project_id"`
	SessionID      string          `json:"session_id"`
	CommandSeq     int64           `json:"command_seq"`
	Generation     int64           `json:"generation"`
	Kind           string          `json:"kind"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
	RequestDigest  string          `json:"request_digest"`
	Payload        json.RawMessage `json:"payload"`
	Status         string          `json:"status"`
	AppliedFrameID *int64          `json:"applied_frame_id,omitempty"`
	AppliedPayload json.RawMessage `json:"applied_payload,omitempty"`
	HistoryReset   bool            `json:"history_reset"`
	CreatedAt      time.Time       `json:"created_at"`
	AppliedAt      *time.Time      `json:"applied_at,omitempty"`
}

func (c StageCommand) clone() StageCommand {
	out := c
	out.Payload = append(json.RawMessage(nil), c.Payload...)
	if c.AppliedPayload != nil {
		out.AppliedPayload = append(json.RawMessage(nil), c.AppliedPayload...)
	}
	if c.AppliedFrameID != nil {
		v := *c.AppliedFrameID
		out.AppliedFrameID = &v
	}
	if c.AppliedAt != nil {
		v := *c.AppliedAt
		out.AppliedAt = &v
	}
	return out
}

// StageTake is a Take Log ledger row.
type StageTake struct {
	OrganizationID      string          `json:"organization_id"`
	ProjectID           string          `json:"project_id"`
	SessionID           string          `json:"session_id"`
	TakeID              string          `json:"take_id"`
	IdempotencyKey      string          `json:"idempotency_key"`
	RequestDigest       string          `json:"request_digest"`
	Name                string          `json:"name"`
	State               string          `json:"state"`
	StartFrame          int64           `json:"start_frame"`
	EndFrame            int64           `json:"end_frame"`
	LookReproducibility string          `json:"look_reproducibility"`
	WriteID             string          `json:"write_id"`
	Payload             json.RawMessage `json:"payload"`
	SHA256              string          `json:"sha256"`
	SizeBytes           int64           `json:"size_bytes"`
	ArtifactStoreID     string          `json:"artifact_store_id,omitempty"`
	ArtifactID          string          `json:"artifact_id,omitempty"`
	ArtifactVersionID   string          `json:"artifact_version_id,omitempty"`
	FailureReason       string          `json:"failure_reason,omitempty"`
	CreatedAt           time.Time       `json:"created_at"`
	SealedAt            *time.Time      `json:"sealed_at,omitempty"`
}

func (t StageTake) clone() StageTake {
	out := t
	out.Payload = append(json.RawMessage(nil), t.Payload...)
	if t.SealedAt != nil {
		v := *t.SealedAt
		out.SealedAt = &v
	}
	return out
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
