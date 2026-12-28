package main

// Private stage HTTP surface of world-mcp-server (design
// world-mcp-architecture.live-stage-ue5 §5.2–§5.4, §6.1). The nine
// world.stage.* MCP tools and the twelve POST /internal/v1/world/stage/*
// routes share one handler; the Stage Control Plane stays the only state
// authority. Responses carry only relative facade paths, never Pod addresses
// or the Remote Control port.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"io"
	"math"
	"mime"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/verdantflarehub/verdantflare-app-world/internal/strictjson"
	"github.com/verdantflarehub/verdantflare-app-world/internal/world"
)

const (
	stageRoutePrefix      = "/internal/v1/world/stage/"
	stageFacadePrefix     = "/api/v1/world/stage/"
	stageDataChannelLabel = "vf-stage-control"
	maxSDPBytes           = 60 << 10
	maxICECandidateBytes  = 4 << 10
	// Stays below the Studio gateway's 60 s budget for stage/open: a slow cold start (image pull,
	// cook) returns the current state and the client keeps polling status instead of a 408.
	defaultStageOpenWait = 45 * time.Second
	replayWidth          = 1920
	replayHeight         = 1080
	replayCyclesSamples  = 4096
)

var stageForbiddenKeys = []string{"organization_id", "subject_id", "user_id", "token", "endpoint"}

// stageInternalLeak matches internal endpoints that must never leave the
// server (UE Remote Control port, cluster DNS names).
var stageInternalLeak = regexp.MustCompile(`(?i):30010\b|\.svc\.cluster\.local\b`)

var stageActionKnown = func() map[string]bool {
	out := map[string]bool{}
	for _, a := range world.StageHTTPActions {
		out[a] = true
	}
	return out
}()

// ---------------------------------------------------------------------------
// Signaling and replay dependencies

// StageSignalRequest is forwarded to the in-Pod stage supervisor.
type StageSignalRequest struct {
	CanWalk      bool           `json:"can_walk"`
	SessionID    string         `json:"session_id"`
	CallerUserID string         `json:"caller_user_id"`
	SeatRole     string         `json:"seat_role"`
	SDPOffer     string         `json:"sdp_offer,omitempty"`
	ICECandidate map[string]any `json:"ice_candidate,omitempty"`
}

// StageSignalAnswer is the supervisor answer (SDP + optional candidates).
type StageSignalAnswer struct {
	SDPAnswer     string               `json:"sdp_answer"`
	PCGeneration  int64                `json:"pc_generation"`
	ICECandidates []stageICECandidateV `json:"ice_candidates,omitempty"`
	RTCConfig     map[string]any       `json:"rtc_config,omitempty"`
}

// StageSignaler exchanges bounded JSON signaling with vf-frame-bus.
type StageSignaler interface {
	Signal(ctx context.Context, action string, req StageSignalRequest) (StageSignalAnswer, error)
}

// Signal posts to the supervisor's /internal/v1/stage/webrtc/{action}.
func (h *HTTPStageRuntime) Signal(ctx context.Context, action string, req StageSignalRequest) (StageSignalAnswer, error) {
	switch action {
	case "session", "ice", "close":
	default:
		return StageSignalAnswer{}, errInvalid
	}
	raw, _ := json.Marshal(req)
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, h.supervisorURL+"/internal/v1/stage/webrtc/"+action, bytes.NewReader(raw))
	if err != nil {
		return StageSignalAnswer{}, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	resp, err := h.client.Do(hreq)
	if err != nil {
		return StageSignalAnswer{}, fmt.Errorf("%w: %v", errDependency, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	switch {
	case resp.StatusCode == http.StatusForbidden:
		return StageSignalAnswer{}, errStageSeatRequired
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusConflict:
		return StageSignalAnswer{}, errStageNotStreaming
	case resp.StatusCode != http.StatusOK:
		return StageSignalAnswer{}, fmt.Errorf("%w: signaling returned HTTP %d", errDependency, resp.StatusCode)
	}
	var out StageSignalAnswer
	if json.Unmarshal(body, &out) != nil {
		return StageSignalAnswer{}, fmt.Errorf("%w: malformed signaling answer", errDependency)
	}
	return out, nil
}

var _ StageSignaler = (*HTTPStageRuntime)(nil)

// StageReplayPlan is the fully verified L2 replay submission. For
// l2_cycles_plus_dlss5 the executor renders Cycles first and then appends
// the rendered frames to DLSS5Manifest before calling world-dlss5 route_c.
type StageReplayPlan struct {
	ReplayJobID     string                     `json:"replay_job_id"`
	OrganizationID  string                     `json:"organization_id"`
	ProjectID       string                     `json:"project_id"`
	RequestedBy     string                     `json:"requested_by"`
	TakeID          string                     `json:"take_id"`
	TakeSHA256      string                     `json:"take_sha256"`
	TakeArtifact    ContentRef                 `json:"take_artifact"`
	IdempotencyKey  string                     `json:"idempotency_key"`
	RequestDigest   string                     `json:"request_digest"`
	Look            string                     `json:"look_reproducibility"`
	QualityProfile  string                     `json:"quality_profile"`
	RuntimeSlot     string                     `json:"runtime_slot"`
	AwaitL1Release  bool                       `json:"await_l1_release"`
	Cycles          stageReplayCycles          `json:"cycles"`
	DLSS5Manifest   *dlss5TakeSequenceManifest `json:"dlss5_manifest,omitempty"`
	SetRevisionID   string                     `json:"set_revision_id"`
	SceneGLBSHA256  string                     `json:"scene_glb_sha256"`
	StageRigSHA256  string                     `json:"stage_rig_sha256"`
	FrameCount      int64                      `json:"frame_count"`
	FPS             int                        `json:"fps"`
	ManualEV100     float64                    `json:"manual_ev100"`
	ViewTransform   string                     `json:"view_transform"`
	WorkingSpace    string                     `json:"working_space"`
	ForbidUE5Assets bool                       `json:"forbid_ue5_assets"`
}

type stageReplayCycles struct {
	Samples int `json:"samples"`
	Width   int `json:"width"`
	Height  int `json:"height"`
}

type dlss5TrackEntry struct {
	FrameID        int64   `json:"frame_id"`
	Enabled        bool    `json:"enabled"`
	Preset         string  `json:"preset"`
	Passes         int     `json:"passes"`
	Intensity      float64 `json:"intensity"`
	LocalTone      float64 `json:"local_tone"`
	LocalStructure float64 `json:"local_structure"`
	HistoryReset   int     `json:"history_reset"`
}

// dlss5TakeSequenceManifest mirrors world-dlss5 DLSSManifest(mode=take_sequence)
// without frames, which only exist after the Cycles render.
type dlss5TakeSequenceManifest struct {
	Route          string            `json:"route"`
	RuntimeVersion string            `json:"runtime_version"`
	Capability     string            `json:"capability"`
	Mode           string            `json:"mode"`
	Purpose        string            `json:"purpose"`
	Passes         int               `json:"passes"`
	Width          int               `json:"width"`
	Height         int               `json:"height"`
	TakeID         string            `json:"take_id"`
	EnhancerTrack  []dlss5TrackEntry `json:"enhancer_track"`
}

// StageReplayReceipt is the executor acknowledgement.
type StageReplayReceipt struct {
	ReplayJobID string `json:"replay_job_id"`
	Status      string `json:"status"`
}

// StageReplayExecutor accepts verified replay plans. It must be idempotent on
// (organization, project, idempotency_key) and reject a different
// request_digest with 409.
type StageReplayExecutor interface {
	EnhancerAvailable(ctx context.Context) (bool, string)
	Submit(ctx context.Context, plan StageReplayPlan) (StageReplayReceipt, error)
}

// HTTPStageReplayExecutor submits plans to the L2 replay bridge.
type HTTPStageReplayExecutor struct {
	baseURL    string
	token      string
	client     *http.Client
	routeCURLs []string
}

func NewHTTPStageReplayExecutor(baseURL, token, caFile string, routeCURLs ...string) (*HTTPStageReplayExecutor, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" || strings.TrimSpace(token) == "" {
		return nil, nil
	}
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		return nil, errors.New("invalid WORLD_STAGE_REPLAY_URL")
	}
	if len(strings.TrimSpace(token)) < 16 {
		return nil, errors.New("WORLD_STAGE_REPLAY_TOKEN is required")
	}
	client, err := newHTTPClientWithCA(caFile, 30*time.Second)
	if err != nil {
		return nil, err
	}
	var urls []string
	for _, u := range routeCURLs {
		if strings.TrimSpace(u) != "" {
			urls = append(urls, strings.TrimSpace(u))
		}
	}
	return &HTTPStageReplayExecutor{baseURL: base, token: strings.TrimSpace(token), client: client, routeCURLs: urls}, nil
}

// EnhancerAvailable reports whether an offline route_c (world-dlss5) runtime
// is provisioned. world-dlss5 itself fails closed with
// ROUTE_RUNTIME_UNAVAILABLE if its NGX daemon is not reachable at run time.
func (e *HTTPStageReplayExecutor) EnhancerAvailable(context.Context) (bool, string) {
	if len(e.routeCURLs) == 0 {
		return false, "route_c world-dlss5 is not provisioned"
	}
	return true, ""
}

func (e *HTTPStageReplayExecutor) Submit(ctx context.Context, plan StageReplayPlan) (StageReplayReceipt, error) {
	raw, err := json.Marshal(plan)
	if err != nil {
		return StageReplayReceipt{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.baseURL+"/internal/v1/world/stage-replay/jobs", bytes.NewReader(raw))
	if err != nil {
		return StageReplayReceipt{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+e.token)
	req.Header.Set("Idempotency-Key", plan.IdempotencyKey)
	resp, err := e.client.Do(req)
	if err != nil {
		return StageReplayReceipt{}, stageErr(http.StatusServiceUnavailable, "REPLAY_BACKEND_UNAVAILABLE", "L2 replay backend unreachable")
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	switch {
	case resp.StatusCode == http.StatusConflict:
		return StageReplayReceipt{}, errStageIdemConflict
	case resp.StatusCode == http.StatusServiceUnavailable:
		return StageReplayReceipt{}, stageErr(http.StatusServiceUnavailable, "ROUTE_RUNTIME_UNAVAILABLE", "L2 replay runtime unavailable")
	case resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusCreated:
		return StageReplayReceipt{}, stageErr(http.StatusServiceUnavailable, "REPLAY_BACKEND_UNAVAILABLE", "L2 replay backend returned HTTP %d", resp.StatusCode)
	}
	var out StageReplayReceipt
	if json.Unmarshal(body, &out) != nil || out.ReplayJobID != plan.ReplayJobID || out.Status == "" {
		return StageReplayReceipt{}, stageErr(http.StatusServiceUnavailable, "REPLAY_BACKEND_UNAVAILABLE", "malformed L2 replay receipt")
	}
	return out, nil
}

// stageFromEnv builds the Stage Control Plane when world-stage-ue5 is
// provisioned; otherwise stage routes fail closed with 503.
func stageFromEnv(pool *pgxpool.Pool, projects ProjectClient, artifacts ArtifactClient) (*StageControlPlane, error) {
	if strings.TrimSpace(os.Getenv("WORLD_STAGE_UE5_CONTROL_URL")) == "" || strings.TrimSpace(os.Getenv("WORLD_STAGE_UE5_CONTROL_TOKEN")) == "" {
		// Not provisioned (no URL or the optional access secret is absent).
		return nil, nil
	}
	ctrl, err := NewHTTPStageControlClient(os.Getenv("WORLD_STAGE_UE5_CONTROL_URL"), os.Getenv("WORLD_STAGE_UE5_CONTROL_TOKEN"), os.Getenv("WORLD_STAGE_UE5_CONTROL_CA_FILE"))
	if err != nil || ctrl == nil {
		return nil, err
	}
	rt, err := NewHTTPStageRuntime(os.Getenv("WORLD_STAGE_UE5_SUPERVISOR_URL"), os.Getenv("WORLD_STAGE_UE5_RC_URL"), os.Getenv("WORLD_STAGE_UE5_RC_OBJECT_PATH"), os.Getenv("WORLD_STAGE_UE5_CA_FILE"))
	if err != nil {
		return nil, err
	}
	if rt == nil {
		return nil, errors.New("WORLD_STAGE_UE5_SUPERVISOR_URL and WORLD_STAGE_UE5_RC_URL are required with WORLD_STAGE_UE5_CONTROL_URL")
	}
	var cooker StageCooker
	if c, cerr := NewHTTPStageCooker(os.Getenv("WORLD_STAGE_REPLAY_URL"), os.Getenv("WORLD_STAGE_REPLAY_TOKEN"), os.Getenv("WORLD_STAGE_REPLAY_CA_FILE")); cerr == nil && c != nil {
		cooker = c
	}
	cookBase, err := ParseStageCookBase(os.Getenv("WORLD_STAGE_COOK_BASE_DIR"), os.Getenv("WORLD_STAGE_COOK_BASE"), artifacts)
	if err != nil {
		return nil, err
	}
	cp := &StageControlPlane{
		SceneLookup: stageLookupFromPool(pool), Store: NewPostgresStageStore(pool), Projects: projects, Artifacts: artifacts,
		Packages: ProjectStagePackageLoader{Projects: projects, Artifacts: artifacts},
		Leases:   ctrl, Holds: ctrl, Engine: ctrl, Runtime: rt, Cooker: cooker,
		BasePackage:  strings.TrimSpace(os.Getenv("WORLD_STAGE_BASE_PACKAGE")),
		CookInputDir: strings.TrimSpace(os.Getenv("WORLD_STAGE_COOK_INPUT_DIR")),
		CookBase:     cookBase,
	}
	if url := os.Getenv("WORLD_STAGE_UE5_2_CONTROL_URL"); url != "" {
		c, e := NewHTTPStageControlClient(url, os.Getenv("WORLD_STAGE_UE5_CONTROL_TOKEN"), os.Getenv("WORLD_STAGE_UE5_CONTROL_CA_FILE"))
		if e != nil || c == nil {
			return nil, errors.New("invalid secondary stage control")
		}
		r, e := NewHTTPStageRuntime(os.Getenv("WORLD_STAGE_UE5_2_SUPERVISOR_URL"), os.Getenv("WORLD_STAGE_UE5_2_RC_URL"), os.Getenv("WORLD_STAGE_UE5_RC_OBJECT_PATH"), os.Getenv("WORLD_STAGE_UE5_CA_FILE"))
		if e != nil || r == nil {
			return nil, errors.New("invalid secondary stage runtime")
		}
		cp.PeakBudgetMiB = 5900
		for _, id := range strings.Split(os.Getenv("WORLD_STAGE_GPU_UUIDS"), ",") {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if !strings.HasPrefix(id, "GPU-") {
				return nil, errors.New("invalid WORLD_STAGE_GPU_UUIDS")
			}
			if _, err := uuid.Parse(strings.TrimPrefix(id, "GPU-")); err != nil {
				return nil, errors.New("invalid WORLD_STAGE_GPU_UUIDS")
			}
			cp.GPUInventory = append(cp.GPUInventory, id)
		}
		cp.Second = &StageControlPlane{Slot: secondSlot, Store: cp.Store, Projects: projects, Artifacts: artifacts, Packages: cp.Packages, Leases: c, Holds: c, Engine: c, Runtime: r, Cooker: cooker, BasePackage: cp.BasePackage, CookInputDir: cp.CookInputDir, CookBase: cookBase}
	}
	return cp, nil
}

type HTTPStageCooker struct {
	baseURL string
	token   string
	client  *http.Client
}

func NewHTTPStageCooker(baseURL, token, caFile string) (*HTTPStageCooker, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" || len(strings.TrimSpace(token)) < 16 {
		return nil, nil
	}
	c, err := newHTTPClientWithCA(caFile, 5*time.Minute)
	if err != nil {
		return nil, err
	}
	return &HTTPStageCooker{baseURL: base, token: strings.TrimSpace(token), client: c}, nil
}

func (c *HTTPStageCooker) Ensure(ctx context.Context, req StageCookRequest) (StageCookStatus, error) {
	raw, _ := json.Marshal(req)
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/internal/v1/stage/cook/ensure", bytes.NewReader(raw))
	if err != nil {
		return StageCookStatus{}, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.client.Do(hreq)
	if err != nil {
		return StageCookStatus{}, fmt.Errorf("%w: %v", errDependency, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if resp.StatusCode != http.StatusOK {
		return StageCookStatus{}, fmt.Errorf("%w: cook ensure HTTP %d", errDependency, resp.StatusCode)
	}
	var out StageCookStatus
	if json.Unmarshal(body, &out) != nil || out.State == "" {
		return StageCookStatus{}, fmt.Errorf("%w: malformed cook ensure status", errDependency)
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Response views

type stageEnhancerView struct {
	Mode                 string  `json:"mode"`
	ActiveMode           string  `json:"active_mode"`
	Preset               string  `json:"preset"`
	Passes               int     `json:"passes"`
	Intensity            float64 `json:"intensity"`
	LocalTone            float64 `json:"local_tone"`
	LocalStructure       float64 `json:"local_structure"`
	SplitX               float64 `json:"split_x"`
	Transport            string  `json:"transport"`
	Revision             int64   `json:"revision"`
	AppliedRevision      int64   `json:"applied_revision"`
	FallbackActive       bool    `json:"fallback_active"`
	FallbackReason       string  `json:"fallback_reason,omitempty"`
	CooldownRemainingSec float64 `json:"cooldown_remaining_sec"`
	E2Status             string  `json:"e2_status"`
}

type stageEnhancerCaps struct {
	Available           bool     `json:"available"`
	ActiveTransport     string   `json:"active_transport"`
	SupportedTransports []string `json:"supported_transports"`
	E2Status            string   `json:"e2_status"`
	RuntimeVersion      string   `json:"runtime_version"`
	Preset              string   `json:"preset"`
	UnavailableReason   string   `json:"unavailable_reason,omitempty"`
}

type stageCapabilities struct {
	Enhancer stageEnhancerCaps `json:"enhancer"`
}

// stageTelemetryView exposes the four frame segments by their stage names.
type stageTelemetryView struct {
	Window       int     `json:"window"`
	FPS          float64 `json:"fps"`
	FrameID      int64   `json:"frame_id"`
	P50MS        float64 `json:"p50_ms"`
	P99MS        float64 `json:"p99_ms"`
	UERenderMS   float64 `json:"ue_render_ms"`
	DLSS5MS      float64 `json:"dlss5_ms"`
	BusComposeMS float64 `json:"bus_compose_ms"`
	NVENCMS      float64 `json:"nvenc_ms"`
}

type stageSignalingView struct {
	Session          string `json:"session"`
	ICE              string `json:"ice"`
	Close            string `json:"close"`
	DataChannelLabel string `json:"datachannel_label"`
	MaxBodyBytes     int    `json:"max_body_bytes"`
}

type stageSessionView struct {
	Progress          string                      `json:"progress,omitempty"`
	Collision         bool                        `json:"collision"`
	SessionID         string                      `json:"session_id"`
	StageSessionID    string                      `json:"stage_session_id"`
	ProjectID         string                      `json:"project_id"`
	SetRevisionID     string                      `json:"set_revision_id"`
	State             string                      `json:"state"`
	Generation        int64                       `json:"generation"`
	SeatRole          string                      `json:"seat_role"`
	SeatGeneration    int64                       `json:"seat_generation"`
	Signaling         stageSignalingView          `json:"signaling"`
	Enhancer          stageEnhancerView           `json:"enhancer"`
	Capabilities      stageCapabilities           `json:"capabilities"`
	Lights            map[string]StageLightState  `json:"lights"`
	Camera            StageCameraState            `json:"camera"`
	Cameras           map[string]StageCameraState `json:"cameras"`
	CommandSeq        int64                       `json:"command_seq"`
	IdleTimeoutSec    int                         `json:"idle_timeout_sec"`
	IdleRemainingSec  float64                     `json:"idle_remaining_sec"`
	LeaseRemainingSec *float64                    `json:"lease_remaining_sec,omitempty"`
	Telemetry         *stageTelemetryView         `json:"telemetry,omitempty"`
	RTCConfig         map[string]any              `json:"rtc_config,omitempty"`
	SealingReason     string                      `json:"sealing_reason,omitempty"`
	FailureReason     string                      `json:"failure_reason,omitempty"`
	SettleOverdue     bool                        `json:"settle_overdue,omitempty"`
	Replayed          bool                        `json:"replayed,omitempty"`
	Hold              *StageHold                  `json:"hold,omitempty"`
}

func stageSignaling() stageSignalingView {
	return stageSignalingView{Session: stageFacadePrefix + "webrtc/session", ICE: stageFacadePrefix + "webrtc/ice", Close: stageFacadePrefix + "webrtc/close",
		DataChannelLabel: stageDataChannelLabel, MaxBodyBytes: world.StageSignalingMaxBody}
}

// honestTransports never advertises e2 (reserved pending the Wine upgrade)
// and always keeps the e0 pass-through.
func honestTransports(in []string) []string {
	out := []string{"e0"}
	for _, t := range in {
		if t == "e1" && !containsString(out, "e1") {
			out = append(out, t)
		}
	}
	return out
}

func enhancerViews(es EnhancerState, now time.Time) (stageEnhancerView, stageCapabilities) {
	active := es.ActiveMode
	if active == "" {
		active = "off"
	}
	transport := es.Spec.Transport
	if transport == "" || transport == "e2" {
		transport = es.Capabilities.ActiveTransport
	}
	if transport == "" || transport == "e2" {
		transport = "e0"
	}
	v := stageEnhancerView{Mode: es.Spec.Mode, ActiveMode: active, Preset: StagePreset, Passes: es.Spec.Passes, Intensity: es.Spec.Intensity,
		LocalTone: es.Spec.LocalTone, LocalStructure: es.Spec.LocalStructure, SplitX: es.Spec.SplitX, Transport: transport,
		Revision: es.Revision, AppliedRevision: es.AppliedRevision, FallbackActive: es.Fallback.Active, E2Status: StageE2Status}
	if es.Fallback.Active {
		v.FallbackReason = es.Fallback.Reason
		v.CooldownRemainingSec = math.Max(0, es.Fallback.CooldownUntil.Sub(now).Seconds())
	}
	activeTransport := es.Capabilities.ActiveTransport
	if activeTransport == "" || activeTransport == "e2" {
		activeTransport = "e0"
	}
	runtime := es.Capabilities.RuntimeVersion
	if runtime == "" && es.Capabilities.Available {
		runtime = StageNGXRuntime
	}
	if !es.Capabilities.Available {
		// No NGX runtime is loaded: do not advertise a version.
		runtime = ""
	}
	caps := stageCapabilities{Enhancer: stageEnhancerCaps{Available: es.Capabilities.Available, ActiveTransport: activeTransport,
		SupportedTransports: honestTransports(es.Capabilities.SupportedTransports), E2Status: StageE2Status, RuntimeVersion: runtime,
		Preset: StagePreset, UnavailableReason: es.Capabilities.UnavailableReason}}
	return v, caps
}

func telemetryView(t *StageTelemetry) *stageTelemetryView {
	if t == nil {
		return nil
	}
	return &stageTelemetryView{Window: t.Window, FPS: t.FPS, FrameID: t.LastFrameID, P50MS: t.P50MS, P99MS: t.P99MS,
		UERenderMS: t.UEGPUMS, DLSS5MS: t.EnhancerGPUMS, BusComposeMS: t.BusWaitMS, NVENCMS: t.EncodeMS}
}

func seatRole(seat StageSeat, userID string) string {
	if seat.DirectorUserID != "" && seat.DirectorUserID == userID {
		return "director"
	}
	return "observer"
}

func (s *Server) stageView(ctx context.Context, auth Authority, projectID, sessionID string) (stageSessionView, error) {
	v, err := s.stage.Status(ctx, auth, projectID, sessionID)
	if err != nil {
		return stageSessionView{}, err
	}
	enh, caps := enhancerViews(v.Enhancer, s.stage.now())
	role := seatRole(v.Seat, auth.UserID)
	if role == "director" && s.stage.authorize(ctx, auth, projectID, true) != nil {
		role = "observer"
	}
	return stageSessionView{Progress: v.Progress, Collision: v.Collision, SessionID: v.SessionID, StageSessionID: v.SessionID, ProjectID: v.ProjectID, SetRevisionID: v.SetRevisionID,
		State: v.State, Generation: v.Generation, SeatRole: role, SeatGeneration: v.Seat.Generation,
		Signaling: stageSignaling(), Enhancer: enh, Capabilities: caps, Lights: v.Lights, Camera: v.Camera, Cameras: v.Cameras,
		CommandSeq: v.CommandSeq, IdleTimeoutSec: v.IdleTimeoutSec, IdleRemainingSec: v.IdleRemainingSec, LeaseRemainingSec: v.LeaseRemainingSec,
		Telemetry: telemetryView(v.Telemetry), RTCConfig: v.RTCConfig, SealingReason: v.SealingReason, FailureReason: v.FailureReason, SettleOverdue: v.SettleOverdue, Hold: v.Hold}, nil
}

type stageCommandView struct {
	SessionID      string             `json:"session_id"`
	StageSessionID string             `json:"stage_session_id"`
	CommandSeq     int64              `json:"command_seq"`
	Generation     int64              `json:"generation"`
	Status         string             `json:"status"`
	AppliedFrameID *int64             `json:"applied_frame_id,omitempty"`
	HistoryReset   bool               `json:"history_reset"`
	Replayed       bool               `json:"replayed"`
	Enhancer       *stageEnhancerView `json:"enhancer,omitempty"`
	Capabilities   *stageCapabilities `json:"capabilities,omitempty"`
}

func (s *Server) commandView(r StageCommandResult) stageCommandView {
	out := stageCommandView{SessionID: r.SessionID, StageSessionID: r.SessionID, CommandSeq: r.CommandSeq, Generation: r.Generation,
		Status: r.Status, AppliedFrameID: r.AppliedFrameID, HistoryReset: r.HistoryReset, Replayed: r.Replayed}
	if r.Enhancer != nil {
		enh, caps := enhancerViews(*r.Enhancer, s.stage.now())
		out.Enhancer, out.Capabilities = &enh, &caps
	}
	return out
}

// ---------------------------------------------------------------------------
// HTTP entry

func writeStageError(w http.ResponseWriter, auth Authority, err error) {
	se := asStageError(err)
	if auth.RequestID != "" {
		w.Header().Set("X-Request-Id", auth.RequestID)
	}
	body := map[string]any{"code": se.Code, "message": se.Message}
	if se.Occupancy != nil {
		body["occupancy"] = se.Occupancy
	}
	if se.FieldPath != "" {
		body["field_path"] = se.FieldPath
	}
	writeJSON(w, se.HTTPStatus, map[string]any{"error": body})
}

func stageBadRequest(code, field, msg string) *StageError {
	return stageFieldErr(http.StatusBadRequest, code, field, "%s", msg)
}

// serveStageHTTP handles POST /internal/v1/world/stage/{action}.
func (s *Server) serveStageHTTP(w http.ResponseWriter, r *http.Request, auth Authority, action string) {
	w.Header().Set(world.StageProtocolHeader, world.StageProtocolValue)
	if !stageActionKnown[action] {
		writeStageError(w, auth, stageErr(http.StatusNotFound, "NOT_FOUND", "unknown stage action"))
		return
	}
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if r.Method != http.MethodPost || r.URL.RawQuery != "" || err != nil || mt != "application/json" || r.Header.Get("Content-Encoding") != "" {
		writeStageError(w, auth, stageBadRequest("INVALID_ARGUMENT", "", "POST application/json without query or encoding is required"))
		return
	}
	limit := world.StageMaxBody(action)
	raw, err := io.ReadAll(io.LimitReader(r.Body, int64(limit)+1))
	if err != nil || len(raw) > limit {
		writeStageError(w, auth, stageErr(http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "stage request exceeds %d bytes", limit))
		return
	}
	var generic any
	if strictjson.Decode(bytes.NewReader(raw), int64(limit), &generic) != nil {
		writeStageError(w, auth, stageBadRequest("INVALID_ARGUMENT", "", "malformed JSON"))
		return
	}
	top, ok := generic.(map[string]any)
	if !ok {
		writeStageError(w, auth, stageBadRequest("INVALID_ARGUMENT", "", "request must be a JSON object"))
		return
	}
	for _, key := range stageForbiddenKeys {
		if _, present := top[key]; present {
			writeStageError(w, auth, stageBadRequest("FORBIDDEN_CLIENT_IDENTITY", key, "identity and endpoints are injected by the trusted host"))
			return
		}
	}
	if headers := r.Header.Values("Idempotency-Key"); len(headers) > 1 {
		writeStageError(w, auth, stageBadRequest("IDEMPOTENCY_KEY_MISMATCH", "idempotency_key", "Idempotency-Key must be supplied at most once"))
		return
	} else if len(headers) == 1 {
		if v, present := top["idempotency_key"]; present && v != headers[0] {
			writeStageError(w, auth, stageBadRequest("IDEMPOTENCY_KEY_MISMATCH", "idempotency_key", "Idempotency-Key header and idempotency_key differ"))
			return
		}
		top["idempotency_key"] = headers[0]
	}
	if s.stage == nil {
		writeStageError(w, auth, stageErr(http.StatusServiceUnavailable, "STAGE_BACKEND_UNAVAILABLE", "live stage control plane is not provisioned"))
		return
	}
	body, _ := json.Marshal(top)
	decode := func(dst any) error {
		// The bytes already passed strictjson (bounded, no duplicate keys or
		// nulls); stage inputs carry optional numeric fields whose explicit
		// zero values are meaningful, so only unknown fields are refused here.
		d := json.NewDecoder(bytes.NewReader(body))
		d.DisallowUnknownFields()
		if d.Decode(dst) != nil {
			return stageBadRequest("INVALID_ARGUMENT", "", "request contains unknown or malformed fields")
		}
		return nil
	}
	out, err := s.dispatchStage(r.Context(), auth, action, decode)
	if err != nil {
		writeStageError(w, auth, err)
		return
	}
	encoded, err := json.Marshal(out)
	if err != nil || stageInternalLeak.Match(encoded) {
		writeStageError(w, auth, stageErr(http.StatusBadGateway, "UNSAFE_UPSTREAM_ENDPOINT", "response withheld: internal endpoint detected"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(append(encoded, '\n'))
}

// stageScope resolves (project_id, session_id). Browser calls may send only
// stage_session_id; the session's organization must match the caller.
func (s *Server) stageScope(ctx context.Context, auth Authority, projectID, sessionID, alias string) (string, string, error) {
	sid := sessionID
	if sid == "" {
		sid = alias
	} else if alias != "" && alias != sid {
		return "", "", stageBadRequest("INVALID_ARGUMENT", "stage_session_id", "session_id and stage_session_id differ")
	}
	if e := validStageKey("session_id", sid); e != nil {
		return "", "", e
	}
	if projectID != "" {
		return projectID, sid, nil
	}
	sess, err := s.stage.Store.LoadSession(ctx, sid)
	if err != nil {
		return "", "", err
	}
	if sess.OrganizationID != auth.OrganizationID {
		return "", "", errStageNotFound
	}
	return sess.ProjectID, sid, nil
}

// requireDirector enforces the exclusive director seat for stage writes;
// observers are read-only collaborators (status and signaling only).
func (s *Server) requireDirector(ctx context.Context, auth Authority, projectID, sessionID string) (StageSession, error) {
	sess, err := s.stageSessionFor(ctx, auth, projectID, sessionID, true)
	if err != nil {
		return StageSession{}, err
	}
	if seatRole(sess.Control.Seat, auth.UserID) != "director" {
		return StageSession{}, errStageSeatRequired
	}
	return sess, nil
}

// stageSessionFor authorizes and loads a session for request normalization.
func (s *Server) stageSessionFor(ctx context.Context, auth Authority, projectID, sessionID string, write bool) (StageSession, error) {
	if err := s.stage.authorize(ctx, auth, projectID, write); err != nil {
		return StageSession{}, err
	}
	return s.stage.Store.GetSession(ctx, auth.OrganizationID, projectID, sessionID)
}

type stageSpecHTTP struct {
	Mode           string  `json:"mode"`
	Passes         int     `json:"passes"`
	Intensity      float64 `json:"intensity"`
	LocalTone      float64 `json:"local_tone"`
	LocalStructure float64 `json:"local_structure"`
	SplitX         float64 `json:"split_x"`
	Transport      string  `json:"transport,omitempty"`
	Preset         string  `json:"preset,omitempty"`
}

func (p stageSpecHTTP) spec(field string) (EnhancerSpec, error) {
	if p.Preset != "" && p.Preset != StagePreset {
		return EnhancerSpec{}, stageFieldErr(http.StatusUnprocessableEntity, "INVALID_ENHANCER_SPEC", field+".preset", "preset must be %s", StagePreset)
	}
	return EnhancerSpec{Mode: p.Mode, Passes: p.Passes, Intensity: p.Intensity, LocalTone: p.LocalTone, LocalStructure: p.LocalStructure, SplitX: p.SplitX, Transport: p.Transport}, nil
}

type stageRef struct {
	SessionID      string `json:"session_id"`
	StageSessionID string `json:"stage_session_id"`
	ProjectID      string `json:"project_id"`
	IdempotencyKey string `json:"idempotency_key"`
	// CommandSeq is the browser's local counter; the control plane allocates
	// the authoritative monotonic command_seq.
	CommandSeq *int64 `json:"command_seq,omitempty"`
}

func (s *Server) dispatchStage(ctx context.Context, auth Authority, action string, decode func(any) error) (any, error) {
	switch action {
	case "open":
		return s.stageOpen(ctx, auth, decode)
	case "list":
		if err := decode(&struct{}{}); err != nil {
			return nil, err
		}
		return s.stage.list(ctx, auth)
	case "status":
		var req struct {
			stageRef
			Keepalive bool `json:"keepalive"`
		}
		if err := decode(&req); err != nil {
			return nil, err
		}
		project, sid, err := s.stageScope(ctx, auth, req.ProjectID, req.SessionID, req.StageSessionID)
		if err != nil {
			return nil, err
		}
		if req.Keepalive {
			if err := s.stage.Touch(ctx, auth, project, sid); err != nil {
				return nil, err
			}
		}
		return s.stageView(ctx, auth, project, sid)
	case "backdrop":
		var req struct {
			ProjectID     string `json:"project_id"`
			SetRevisionID string `json:"set_revision_id"`
		}
		if err := decode(&req); err != nil {
			return nil, err
		}
		return s.stage.Backdrop(ctx, auth, req.ProjectID, req.SetRevisionID)
	case "control_light":
		return s.stageControlLight(ctx, auth, decode)
	case "sequence_lights":
		return s.stageSequenceLights(ctx, auth, decode)
	case "set_camera":
		return s.stageSetCamera(ctx, auth, decode)
	case "enhancer/set":
		var req struct {
			stageRef
			Spec             *stageSpecHTTP `json:"spec"`
			ExpectedRevision *int64         `json:"expected_revision"`
		}
		if err := decode(&req); err != nil {
			return nil, err
		}
		if req.Spec == nil {
			return nil, stageBadRequest("INVALID_ARGUMENT", "spec", "spec is required")
		}
		spec, err := req.Spec.spec("spec")
		if err != nil {
			return nil, err
		}
		project, sid, err := s.stageScope(ctx, auth, req.ProjectID, req.SessionID, req.StageSessionID)
		if err != nil {
			return nil, err
		}
		if _, err := s.requireDirector(ctx, auth, project, sid); err != nil {
			return nil, err
		}
		res, err := s.stage.SetEnhancer(ctx, auth, project, sid, spec, req.ExpectedRevision, req.IdempotencyKey)
		if err != nil {
			return nil, err
		}
		return s.commandView(res), nil
	case "transfer_director":
		var req struct {
			stageRef
			ToUserID string `json:"to_user_id"`
		}
		if err := decode(&req); err != nil {
			return nil, err
		}
		project, sid, err := s.stageScope(ctx, auth, req.ProjectID, req.SessionID, req.StageSessionID)
		if err != nil {
			return nil, err
		}
		seat, err := s.stage.TransferDirector(ctx, auth, project, sid, req.ToUserID, req.IdempotencyKey)
		if err != nil {
			return nil, err
		}
		return map[string]any{"session_id": sid, "stage_session_id": sid, "director_user_id": seat.DirectorUserID, "seat_generation": seat.Generation}, nil
	case "webrtc/session", "webrtc/ice", "webrtc/close":
		return s.stageSignal(ctx, auth, strings.TrimPrefix(action, "webrtc/"), decode)
	case "record_take":
		return s.stageRecordTake(ctx, auth, decode)
	case "close":
		var req struct {
			stageRef
			Reason      string `json:"reason"`
			ReleaseHold bool   `json:"release_hold"`
		}
		if err := decode(&req); err != nil {
			return nil, err
		}
		if len(req.Reason) > 64 {
			return nil, stageBadRequest("INVALID_ARGUMENT", "reason", "reason must be at most 64 characters")
		}
		project, sid, err := s.stageScope(ctx, auth, req.ProjectID, req.SessionID, req.StageSessionID)
		if err != nil {
			return nil, err
		}
		sess, err := s.stage.CloseWithHold(ctx, auth, project, sid, req.ReleaseHold)
		if err != nil {
			return nil, err
		}
		out := map[string]any{"session_id": sess.SessionID, "stage_session_id": sess.SessionID, "state": sess.State,
			"sealing_reason": sess.SealingReason, "closing": sess.State == StageSealing || stageTerminal(sess.State)}
		if h := sess.Control.Hold; h != nil {
			out["hold"] = map[string]any{"hold_id": h.HoldID, "state": h.State, "hold_until": h.HoldUntil, "kept_warm": h.active() && !(sess.State == StageSealing || stageTerminal(sess.State))}
		}
		return out, nil
	case "replay_render":
		return s.stageReplay(ctx, auth, decode)
	case "replay_status":
		var req struct {
			ProjectID   string `json:"project_id"`
			ReplayJobID string `json:"replay_job_id"`
		}
		if err := decode(&req); err != nil {
			return nil, err
		}
		if s.replaySched == nil {
			return nil, stageErr(http.StatusServiceUnavailable, "REPLAY_BACKEND_UNAVAILABLE", "L2 replay scheduler is not provisioned")
		}
		if err := s.stage.authorize(ctx, auth, req.ProjectID, false); err != nil {
			return nil, err
		}
		job, err := s.replaySched.Store.GetReplay(ctx, auth.OrganizationID, req.ProjectID, req.ReplayJobID)
		if err != nil {
			return nil, err
		}
		return replayView(job), nil
	}
	return nil, stageErr(http.StatusNotFound, "NOT_FOUND", "unknown stage action")
}

func (s *Server) stageOpen(ctx context.Context, auth Authority, decode func(any) error) (any, error) {
	var req struct {
		ProjectID       string         `json:"project_id"`
		SetRevisionID   string         `json:"set_revision_id"`
		IdempotencyKey  string         `json:"idempotency_key"`
		InitialEnhancer *stageSpecHTTP `json:"initial_enhancer"`
		IdleTimeoutSec  int            `json:"idle_timeout_sec"`
		HoldUntil       *time.Time     `json:"hold_until"`
		// Dashboard navigation context; informational only, never identity.
		AssetID string `json:"asset_id"`
		SetID   string `json:"set_id"`
	}
	if err := decode(&req); err != nil {
		return nil, err
	}
	open := StageOpenRequest{ProjectID: req.ProjectID, SetRevisionID: req.SetRevisionID, IdempotencyKey: req.IdempotencyKey, IdleTimeoutSec: req.IdleTimeoutSec, HoldUntil: req.HoldUntil}
	if world.ValidID(req.AssetID) {
		open.AssetHint = req.AssetID
	}
	if req.InitialEnhancer != nil {
		spec, err := req.InitialEnhancer.spec("initial_enhancer")
		if err != nil {
			return nil, err
		}
		open.InitialEnhancer = &spec
	}
	res, err := s.stage.Open(ctx, auth, open)
	if errors.Is(err, errStageRuntimeBusy) {
		busy := *errStageRuntimeBusy
		busy.Occupancy, _ = s.stage.list(ctx, auth)
		return nil, &busy
	}
	if err != nil {
		return nil, err
	}
	s.waitStageReady(ctx, auth, res.Session)
	v, err := s.stageView(ctx, auth, res.Session.ProjectID, res.Session.SessionID)
	if err != nil {
		return nil, err
	}
	v.Replayed = res.Replayed
	return v, nil
}

// waitStageReady waits (bounded) for the reconciler to bring the session to
// streaming or a closing state; callers may keep polling status afterwards.
func (s *Server) waitStageReady(ctx context.Context, auth Authority, sess StageSession) {
	wait := s.stageOpenWait
	if wait <= 0 {
		return
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		cur, err := s.stage.Store.GetSession(ctx, auth.OrganizationID, sess.ProjectID, sess.SessionID)
		if err != nil || cur.State == StageStreaming || cur.State == StageSealing || stageTerminal(cur.State) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			return
		case <-tick.C:
		}
	}
}

// stageTopLights is the rig's top (key) light: key_top when declared, else every directional light.
func stageTopLights(lights map[string]StageLightState) map[string]bool {
	out := map[string]bool{}
	if _, ok := lights["key_top"]; ok {
		out["key_top"] = true
		return out
	}
	for id, l := range lights {
		if l.Kind == "directional" {
			out[id] = true
		}
	}
	return out
}

func (s *Server) stageControlLight(ctx context.Context, auth Authority, decode func(any) error) (any, error) {
	var req struct {
		stageRef
		LightID         string           `json:"light_id"`
		Patch           *StageLightPatch `json:"patch"`
		PositionM       *[3]float64      `json:"position_m"`
		RotationXYZW    *[4]float64      `json:"rotation_xyzw"`
		AzimuthDeg      *float64         `json:"azimuth_deg"`
		ElevationDeg    *float64         `json:"elevation_deg"`
		Kelvin          *float64         `json:"kelvin"`
		TintRGB         *[3]float64      `json:"tint_rgb"`
		Intensity       *float64         `json:"intensity"`
		IntensityCD     *float64         `json:"intensity_cd"`
		Enabled         *bool            `json:"enabled"`
		ManualEV100     *float64         `json:"manual_ev100"`
		LockedTransform *bool            `json:"locked_transform"`
	}
	if err := decode(&req); err != nil {
		return nil, err
	}
	flat := StageLightPatch{PositionM: req.PositionM, RotationXYZW: req.RotationXYZW, AzimuthDeg: req.AzimuthDeg, ElevationDeg: req.ElevationDeg,
		Kelvin: req.Kelvin, TintRGB: req.TintRGB, Intensity: req.Intensity, Enabled: req.Enabled}
	hasFlat := flat != (StageLightPatch{}) || req.IntensityCD != nil
	if req.Patch != nil && hasFlat {
		return nil, stageBadRequest("INVALID_ARGUMENT", "patch", "use either patch or top-level light fields, not both")
	}
	patch := flat
	if req.Patch != nil {
		patch = *req.Patch
	}
	if req.IntensityCD != nil && patch.Intensity != nil {
		return nil, stageBadRequest("INVALID_ARGUMENT", "intensity_cd", "intensity and intensity_cd are mutually exclusive")
	}
	project, sid, err := s.stageScope(ctx, auth, req.ProjectID, req.SessionID, req.StageSessionID)
	if err != nil {
		return nil, err
	}
	sess, err := s.requireDirector(ctx, auth, project, sid)
	if err != nil {
		return nil, err
	}
	{
		if req.IntensityCD != nil {
			if l, ok := sess.Control.Lights[req.LightID]; ok && l.Unit != "cd" {
				return nil, stageFieldErr(http.StatusUnprocessableEntity, "INTENSITY_UNIT_MISMATCH", "intensity_cd", "light %q is measured in %s", req.LightID, l.Unit)
			}
			patch.Intensity = req.IntensityCD
		}
		if req.ManualEV100 != nil && math.Abs(*req.ManualEV100-sess.Control.Rig.ManualEV100) > 1e-9 {
			return nil, stageFieldErr(http.StatusUnprocessableEntity, "MANUAL_EV100_FIXED", "manual_ev100", "manual_ev100 is fixed by the Stage Rig at %g", sess.Control.Rig.ManualEV100)
		}
		if req.LockedTransform != nil && *req.LockedTransform && (patch.PositionM != nil || patch.RotationXYZW != nil || patch.AzimuthDeg != nil || patch.ElevationDeg != nil) {
			return nil, stageFieldErr(http.StatusUnprocessableEntity, "LIGHT_TRANSFORM_LOCKED", "locked_transform", "transform fields are not allowed while locked_transform is true")
		}
	}
	res, err := s.stage.ControlLight(ctx, auth, project, sid, req.LightID, patch, req.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	return s.commandView(res), nil
}

type stageSequenceStep struct {
	LightID           string   `json:"light_id"`
	StartFrame        int64    `json:"start_frame"`
	EndFrame          int64    `json:"end_frame"`
	TargetIntensity   *float64 `json:"target_intensity"`
	TargetIntensityCD *float64 `json:"target_intensity_cd"`
	Kelvin            *float64 `json:"kelvin"`
	Enabled           *bool    `json:"enabled"`
}

func (s *Server) stageSequenceLights(ctx context.Context, auth Authority, decode func(any) error) (any, error) {
	var req struct {
		stageRef
		Cues           []StageSequenceCue  `json:"cues"`
		LockLights     []string            `json:"lock_lights"`
		DurationFrames int64               `json:"duration_frames"`
		FPS            int                 `json:"fps"`
		Steps          []stageSequenceStep `json:"steps"`
		LockTopLight   bool                `json:"lock_top_light"`
	}
	if err := decode(&req); err != nil {
		return nil, err
	}
	if len(req.Steps) > 0 && len(req.Cues) > 0 {
		return nil, stageBadRequest("INVALID_ARGUMENT", "steps", "use either cues or steps, not both")
	}
	project, sid, err := s.stageScope(ctx, auth, req.ProjectID, req.SessionID, req.StageSessionID)
	if err != nil {
		return nil, err
	}
	cues, lock, duration := req.Cues, append([]string{}, req.LockLights...), req.DurationFrames
	sess, err := s.requireDirector(ctx, auth, project, sid)
	if err != nil {
		return nil, err
	}
	if len(req.Steps) > 0 || req.LockTopLight {
		if len(req.Steps) > 0 {
			cues = nil
			var maxEnd int64
			for i, st := range req.Steps {
				field := fmt.Sprintf("steps[%d]", i)
				if st.EndFrame < st.StartFrame {
					return nil, stageFieldErr(http.StatusUnprocessableEntity, "INVALID_SEQUENCE", field+".end_frame", "end_frame must be >= start_frame")
				}
				if st.TargetIntensity != nil && st.TargetIntensityCD != nil {
					return nil, stageBadRequest("INVALID_ARGUMENT", field+".target_intensity_cd", "target_intensity and target_intensity_cd are mutually exclusive")
				}
				p := StageLightPatch{Intensity: st.TargetIntensity, Kelvin: st.Kelvin, Enabled: st.Enabled}
				if st.TargetIntensityCD != nil {
					if l, ok := sess.Control.Lights[st.LightID]; ok && l.Unit != "cd" {
						return nil, stageFieldErr(http.StatusUnprocessableEntity, "INTENSITY_UNIT_MISMATCH", field+".target_intensity_cd", "light %q is measured in %s", st.LightID, l.Unit)
					}
					p.Intensity = st.TargetIntensityCD
				}
				cues = append(cues, StageSequenceCue{LightID: st.LightID, FrameOffset: st.StartFrame, Patch: p})
				if st.EndFrame > maxEnd {
					maxEnd = st.EndFrame
				}
			}
			if duration == 0 {
				duration = maxEnd + 1
			}
		}
		if req.LockTopLight {
			// The top light itself must not be addressed while it is locked.
			top := stageTopLights(sess.Control.Lights)
			for i, c := range cues {
				if top[c.LightID] {
					return nil, stageFieldErr(http.StatusUnprocessableEntity, "LIGHT_LOCKED", fmt.Sprintf("steps[%d].light_id", i), "top light %q is locked by lock_top_light", c.LightID)
				}
			}
			// Lock every rig light the sequence does not address; the
			// control plane then guarantees they stay untouched.
			addressed := map[string]bool{}
			for _, c := range cues {
				addressed[c.LightID] = true
			}
			ids := make([]string, 0, len(sess.Control.Lights))
			for id := range sess.Control.Lights {
				if !addressed[id] && !containsString(lock, id) {
					ids = append(ids, id)
				}
			}
			sort.Strings(ids)
			lock = append(lock, ids...)
		}
	}
	res, err := s.stage.SequenceLights(ctx, auth, project, sid, cues, lock, duration, req.FPS, req.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	return s.commandView(res), nil
}

func (s *Server) stageSetCamera(ctx context.Context, auth Authority, decode func(any) error) (any, error) {
	var req struct {
		stageRef
		CameraID     string            `json:"camera_id"`
		PoseM        *StageCameraState `json:"pose_m"`
		Transition   string            `json:"transition"`
		HistoryReset *bool             `json:"history_reset"`
	}
	if err := decode(&req); err != nil {
		return nil, err
	}
	transition := req.Transition
	if req.HistoryReset != nil {
		switch {
		case *req.HistoryReset && transition == "":
			transition = "cut"
		case *req.HistoryReset != (transition == "cut"):
			return nil, stageFieldErr(http.StatusUnprocessableEntity, "INVALID_CAMERA", "history_reset", "history_reset is implied by transition: cut resets, spline keeps history")
		}
	}
	project, sid, err := s.stageScope(ctx, auth, req.ProjectID, req.SessionID, req.StageSessionID)
	if err != nil {
		return nil, err
	}
	if _, err := s.requireDirector(ctx, auth, project, sid); err != nil {
		return nil, err
	}
	res, err := s.stage.SetCamera(ctx, auth, project, sid, req.CameraID, req.PoseM, transition, req.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	return s.commandView(res), nil
}

type stageICECandidateV struct {
	Candidate     string `json:"candidate"`
	SDPMid        string `json:"sdp_mid,omitempty"`
	SDPMLineIndex int    `json:"sdp_mline_index"`
}

// webrtcSessionID is derived (not stored) so ice/close can be bound to the
// caller and the current session generation without extra state.
func webrtcSessionID(sess StageSession, userID string) string {
	return "wrtc_" + sha256Hex([]byte(strings.Join([]string{sess.SessionID, userID, fmt.Sprint(sess.Generation)}, "\x00")))[:24]
}

func (s *Server) stageSignal(ctx context.Context, auth Authority, action string, decode func(any) error) (any, error) {
	var req struct {
		stageRef
		OfferSDP        string              `json:"offer_sdp"`
		WebRTCSessionID string              `json:"webrtc_session_id"`
		Candidate       *stageICECandidateV `json:"candidate"`
	}
	if err := decode(&req); err != nil {
		return nil, err
	}
	project, sid, err := s.stageScope(ctx, auth, req.ProjectID, req.SessionID, req.StageSessionID)
	if err != nil {
		return nil, err
	}
	// Observers are read-only collaborators; read permission suffices.
	sess, err := s.stageSessionFor(ctx, auth, project, sid, false)
	if err != nil {
		return nil, err
	}
	wid := webrtcSessionID(sess, auth.UserID)
	role := seatRole(sess.Control.Seat, auth.UserID)
	canWalk := s.stage.authorize(ctx, auth, project, true) == nil
	if !canWalk {
		role = "observer"
	}
	base := map[string]any{"session_id": sid, "stage_session_id": sid, "webrtc_session_id": wid, "seat_role": role, "seat_generation": sess.Control.Seat.Generation}
	if action == "close" && requireStreaming(&sess) != nil {
		// The stage is already sealing or closed; the peer is gone with it.
		base["webrtc_session_id"] = req.WebRTCSessionID
		base["closed"] = true
		return base, nil
	}
	if err := requireStreaming(&sess); err != nil {
		return nil, err
	}
	if action != "session" && req.WebRTCSessionID != wid {
		return nil, stageErr(http.StatusNotFound, "WEBRTC_SESSION_NOT_FOUND", "webrtc session not found")
	}
	signaler, ok := s.stage.target(sess).Runtime.(StageSignaler)
	if !ok || s.stage.target(sess).Runtime == nil {
		return nil, stageErr(http.StatusServiceUnavailable, "STAGE_SIGNALING_UNAVAILABLE", "stage signaling is unavailable")
	}
	sreq := StageSignalRequest{CanWalk: canWalk, SessionID: sid, CallerUserID: auth.UserID, SeatRole: role}
	switch action {
	case "session":
		if !strings.HasPrefix(req.OfferSDP, "v=0") || len(req.OfferSDP) > maxSDPBytes || strings.ContainsRune(req.OfferSDP, 0) {
			return nil, stageFieldErr(http.StatusUnprocessableEntity, "INVALID_SDP", "offer_sdp", "offer_sdp must be a bounded SDP document")
		}
		sreq.SDPOffer = req.OfferSDP
	case "ice":
		if req.Candidate == nil || len(req.Candidate.Candidate) > maxICECandidateBytes || strings.ContainsAny(req.Candidate.Candidate, "\x00\r\n") ||
			(req.Candidate.Candidate != "" && !strings.HasPrefix(req.Candidate.Candidate, "candidate:")) || req.Candidate.SDPMLineIndex < 0 {
			return nil, stageFieldErr(http.StatusUnprocessableEntity, "INVALID_ICE_CANDIDATE", "candidate", "candidate must be a bounded ICE candidate line")
		}
		sreq.ICECandidate = map[string]any{"candidate": req.Candidate.Candidate, "sdpMid": req.Candidate.SDPMid, "sdpMLineIndex": req.Candidate.SDPMLineIndex}
	}
	if err := s.stage.Touch(ctx, auth, project, sid); err != nil {
		return nil, err
	}
	ans, err := signaler.Signal(ctx, action, sreq)
	if err != nil {
		return nil, err
	}
	switch action {
	case "session":
		if !strings.HasPrefix(ans.SDPAnswer, "v=0") || len(ans.SDPAnswer) > maxSDPBytes || stageInternalLeak.MatchString(ans.SDPAnswer) {
			return nil, stageErr(http.StatusBadGateway, "UNSAFE_UPSTREAM_ENDPOINT", "signaling answer withheld")
		}
		cands := []stageICECandidateV{}
		for _, c := range ans.ICECandidates {
			if len(c.Candidate) <= maxICECandidateBytes && !stageInternalLeak.MatchString(c.Candidate) {
				cands = append(cands, c)
			}
		}
		base["answer_sdp"] = ans.SDPAnswer
		base["ice_candidates"] = cands
		// Real PeerConnection generation for this viewer, counted by the runtime from offers (A23).
		base["pc_generation"] = ans.PCGeneration
		base["datachannel_label"] = stageDataChannelLabel
		if len(ans.RTCConfig) > 0 {
			base["rtc_config"] = ans.RTCConfig
		}
	case "ice":
		base["accepted"] = true
	case "close":
		base["closed"] = true
	}
	return base, nil
}

func (s *Server) stageRecordTake(ctx context.Context, auth Authority, decode func(any) error) (any, error) {
	var req struct {
		stageRef
		Name                string `json:"name"`
		StartFrame          *int64 `json:"start_frame"`
		EndFrame            *int64 `json:"end_frame"`
		LookReproducibility string `json:"look_reproducibility"`
		FPS                 *int   `json:"fps"`
		FrameCount          *int64 `json:"frame_count"`
	}
	if err := decode(&req); err != nil {
		return nil, err
	}
	if e := validStageKey("idempotency_key", req.IdempotencyKey); e != nil {
		return nil, e
	}
	if req.FPS != nil && *req.FPS != takeFPS {
		return nil, stageFieldErr(http.StatusUnprocessableEntity, "INVALID_TAKE_WINDOW", "fps", "Take Log v1 records at %d fps", takeFPS)
	}
	if req.FrameCount != nil && (req.StartFrame != nil || req.EndFrame != nil || *req.FrameCount < 1 || *req.FrameCount > maxTakeFrames) {
		return nil, stageFieldErr(http.StatusUnprocessableEntity, "INVALID_TAKE_WINDOW", "frame_count", "frame_count must be 1..%d and exclusive with start_frame/end_frame", maxTakeFrames)
	}
	project, sid, err := s.stageScope(ctx, auth, req.ProjectID, req.SessionID, req.StageSessionID)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(req.Name)
	start, end := req.StartFrame, req.EndFrame
	if _, err := s.requireDirector(ctx, auth, project, sid); err != nil {
		return nil, err
	}
	// A retry with the same key resumes the same take with its frozen window.
	if ex, err := s.stage.Store.GetTakeByKey(ctx, auth.OrganizationID, project, sid, req.IdempotencyKey); err == nil {
		if name == "" {
			name = ex.Name
		}
		if req.FrameCount != nil {
			start, end = &ex.StartFrame, &ex.EndFrame
		}
	} else if !errors.Is(err, errStageNotFound) {
		return nil, err
	} else if req.FrameCount != nil {
		sess, err := s.stage.Store.GetSession(ctx, auth.OrganizationID, project, sid)
		if err != nil {
			return nil, err
		}
		last := sess.Control.LastFrameID
		if s.stage.target(sess).Runtime != nil {
			if t, err := s.stage.target(sess).Runtime.Telemetry(ctx); err == nil && t.LastFrameID > last {
				last = t.LastFrameID
			}
		}
		first := last - *req.FrameCount + 1
		if first < 0 {
			first = 0
		}
		start, end = &first, &last
	}
	if name == "" {
		name = "take " + req.IdempotencyKey
		if len(name) > 200 {
			name = name[:200]
		}
	}
	take, err := s.stage.RecordTake(ctx, auth, project, sid, StageRecordTakeRequest{Name: name, StartFrame: start, EndFrame: end,
		LookReproducibility: req.LookReproducibility, IdempotencyKey: req.IdempotencyKey})
	if err != nil {
		return nil, err
	}
	return map[string]any{"take_id": take.TakeID, "session_id": take.SessionID, "stage_session_id": take.SessionID, "project_id": take.ProjectID,
		"name": take.Name, "state": take.State, "sha256": take.SHA256, "take_sha256": take.SHA256, "size_bytes": take.SizeBytes,
		"artifact_id": take.ArtifactID, "artifact_store_id": take.ArtifactStoreID, "artifact_version_id": take.ArtifactVersionID,
		"start_frame": take.StartFrame, "end_frame": take.EndFrame, "frame_count": take.EndFrame - take.StartFrame + 1,
		"look_reproducibility": take.LookReproducibility}, nil
}

// expandEnhancerTrack converts the sparse applied enhancer events into the
// dense per-frame track required by world-dlss5 take_sequence (frame_id
// relative 0..N-1). split_x never appears; L2 enhances the full frame.
func expandEnhancerTrack(doc TakeLog) ([]dlss5TrackEntry, int, error) {
	n := doc.FrameCount
	events := append([]takeEnhancerEvent{}, doc.EnhancerTrack...)
	sort.SliceStable(events, func(i, j int) bool { return events[i].FrameID < events[j].FrameID })
	if n < 1 || len(events) == 0 || events[0].FrameID > doc.StartFrame {
		return nil, 0, stageErr(http.StatusConflict, "TAKE_INVALID", "take enhancer track does not cover the recorded window")
	}
	// Take frames are the 24 fps camera samples, not consecutive engine frames: entry i takes the
	// enhancer state in force at camera_track[i].frame_id, and a reset on any engine frame since the
	// previous sample (dropped by the resampling) or on the camera sample itself carries to entry i.
	if int64(len(doc.CameraTrack)) != n {
		return nil, 0, stageErr(http.StatusConflict, "TAKE_INVALID", "take camera track has %d samples for frame_count %d", len(doc.CameraTrack), n)
	}
	out := make([]dlss5TrackEntry, n)
	idx, maxPasses, enabled := 0, 1, false
	prevAbs := doc.StartFrame - 1
	for i := int64(0); i < n; i++ {
		abs := doc.CameraTrack[i].FrameID
		if abs <= prevAbs {
			return nil, 0, stageErr(http.StatusConflict, "TAKE_INVALID", "take camera track frame ids must increase (frame %d)", abs)
		}
		reset := 0
		if doc.CameraTrack[i].HistoryReset {
			reset = 1
		}
		for _, ev := range events {
			if ev.HistoryReset && ev.FrameID > prevAbs && ev.FrameID <= abs {
				reset = 1
			}
		}
		for idx+1 < len(events) && events[idx+1].FrameID <= abs {
			idx++
		}
		ev := events[idx]
		passes := ev.Passes
		if passes != 1 && passes != 2 {
			return nil, 0, stageErr(http.StatusConflict, "TAKE_INVALID", "take enhancer track has invalid passes at frame %d", abs)
		}
		prevAbs = abs
		out[i] = dlss5TrackEntry{FrameID: i, Enabled: ev.Enabled, Preset: StagePreset, Passes: passes, Intensity: ev.Intensity,
			LocalTone: ev.LocalTone, LocalStructure: ev.LocalStructure, HistoryReset: reset}
		if ev.Enabled {
			enabled = true
			if passes > maxPasses {
				maxPasses = passes
			}
		}
	}
	if !enabled {
		return nil, 0, stageFieldErr(http.StatusConflict, "LOOK_NOT_REPRODUCIBLE", "look_reproducibility", "no enhancement was applied inside the take window")
	}
	return out, maxPasses, nil
}

func (s *Server) stageReplay(ctx context.Context, auth Authority, decode func(any) error) (any, error) {
	var req struct {
		ProjectID           string `json:"project_id"`
		TakeID              string `json:"take_id"`
		IdempotencyKey      string `json:"idempotency_key"`
		LookReproducibility string `json:"look_reproducibility"`
		QualityProfile      string `json:"quality_profile"`
	}
	if err := decode(&req); err != nil {
		return nil, err
	}
	for field, v := range map[string]string{"project_id": req.ProjectID, "take_id": req.TakeID, "idempotency_key": req.IdempotencyKey} {
		if e := validStageKey(field, v); e != nil {
			return nil, e
		}
	}
	quality := req.QualityProfile
	if quality == "" {
		quality = "master"
	}
	if quality != "master" {
		return nil, stageFieldErr(http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "quality_profile", "quality_profile must be master")
	}
	if req.LookReproducibility != "" && req.LookReproducibility != LookRawCycles && req.LookReproducibility != LookCyclesPlusDLSS5 {
		return nil, stageFieldErr(http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "look_reproducibility", "must be l2_raw_cycles|l2_cycles_plus_dlss5")
	}
	// Ownership (write), sealed state and Artifact SHA-256 are verified before
	// any GPU work is requested; cross-project take_id is invisible.
	if err := s.stage.authorize(ctx, auth, req.ProjectID, true); err != nil {
		return nil, err
	}
	take, doc, err := s.stage.VerifyTakeForReplay(ctx, auth, req.ProjectID, req.TakeID)
	if err != nil {
		return nil, err
	}
	look := doc.LookReproducibility
	if req.LookReproducibility != "" && req.LookReproducibility != look {
		return nil, stageFieldErr(http.StatusConflict, "LOOK_REPRODUCIBILITY_MISMATCH", "look_reproducibility", "take %s was sealed as %s", take.TakeID, look)
	}
	digest, _, err := canonicalDigest(map[string]any{"take_id": take.TakeID, "take_sha256": take.SHA256, "look": look, "quality_profile": quality})
	if err != nil {
		return nil, err
	}
	plan := StageReplayPlan{
		ReplayJobID:    "rpl_" + sha256Hex([]byte(strings.Join([]string{auth.OrganizationID, req.ProjectID, req.IdempotencyKey}, "\x00")))[:32],
		OrganizationID: auth.OrganizationID, ProjectID: req.ProjectID, RequestedBy: auth.UserID, TakeID: take.TakeID, TakeSHA256: take.SHA256,
		TakeArtifact:   ContentRef{StoreID: take.ArtifactStoreID, ArtifactID: take.ArtifactID, VersionID: take.ArtifactVersionID},
		IdempotencyKey: req.IdempotencyKey, RequestDigest: digest, Look: look, QualityProfile: quality, RuntimeSlot: s.stage.slot(),
		Cycles:        stageReplayCycles{Samples: replayCyclesSamples, Width: replayWidth, Height: replayHeight},
		SetRevisionID: doc.Provenance.SetRevisionID, SceneGLBSHA256: doc.Provenance.SceneGLBSHA256, StageRigSHA256: doc.Provenance.StageRigSHA256,
		FrameCount: doc.FrameCount, FPS: doc.FPS, ManualEV100: doc.Color.ManualEV100, ViewTransform: doc.Color.ViewTransform,
		WorkingSpace: doc.Color.WorkingSpace, ForbidUE5Assets: true,
	}
	// Never preempt the live stage: an L1 session on the same physical slot
	// (including one still sealing) gates execution until it is released.
	active, err := s.stage.Store.ListActiveSessions(ctx)
	if err != nil {
		return nil, err
	}
	for _, a := range active {
		if !stageTerminal(a.State) {
			plan.AwaitL1Release = true
		}
	}
	if s.replay == nil {
		return nil, stageErr(http.StatusServiceUnavailable, "REPLAY_BACKEND_UNAVAILABLE", "L2 replay backend is not provisioned")
	}
	routes := []string{"cycles"}
	if look == LookCyclesPlusDLSS5 {
		// Fail closed: plus_dlss5 is never downgraded to raw Cycles. With the persisted scheduler the
		// enhancer runs inside the leased Cycles Pod (A19) and a missing NGX runtime fails the job there.
		if ok, reason := s.replay.EnhancerAvailable(ctx); !ok && s.replaySched == nil {
			return nil, stageErr(http.StatusServiceUnavailable, "ROUTE_RUNTIME_UNAVAILABLE", "offline DLSS 5 runtime unavailable (%s); l2_cycles_plus_dlss5 cannot be reproduced", reason)
		}
		track, passes, err := expandEnhancerTrack(doc)
		if err != nil {
			return nil, err
		}
		runtime := doc.Provenance.NGXRuntimeVersion
		if runtime == "" {
			runtime = StageNGXRuntime
		}
		plan.DLSS5Manifest = &dlss5TakeSequenceManifest{Route: "route_c", RuntimeVersion: runtime, Capability: "dlss5_sim2real", Mode: "take_sequence",
			Purpose: "display_only", Passes: passes, Width: replayWidth, Height: replayHeight, TakeID: take.TakeID, EnhancerTrack: track}
		if s.replaySched != nil {
			routes = append(routes, "dlss5_in_cycles_pod")
		} else {
			routes = append(routes, "route_c")
		}
	}
	if s.replaySched != nil {
		// Persisted execution (T3.6): the scheduler runs the job once the slot's L1 is released.
		rawPlan, err := json.Marshal(plan)
		if err != nil {
			return nil, err
		}
		job, created, err := s.replaySched.Store.CreateReplay(ctx, StageReplay{OrganizationID: auth.OrganizationID, ProjectID: req.ProjectID, ReplayJobID: plan.ReplayJobID,
			TakeID: take.TakeID, IdempotencyKey: req.IdempotencyKey, RequestDigest: digest, LookReproducibility: look, QualityProfile: quality,
			Plan: rawPlan, RuntimeSlot: plan.RuntimeSlot})
		if err != nil {
			return nil, err
		}
		return map[string]any{"replay_job_id": job.ReplayJobID, "status": job.State, "replayed": !created, "project_id": req.ProjectID, "take_id": take.TakeID,
			"take_sha256": take.SHA256, "look_reproducibility": look, "quality_profile": quality, "routes": routes,
			"awaiting_l1_release": plan.AwaitL1Release}, nil
	}
	receipt, err := s.replay.Submit(ctx, plan)
	if err != nil {
		return nil, err
	}
	return map[string]any{"replay_job_id": receipt.ReplayJobID, "status": receipt.Status, "project_id": req.ProjectID, "take_id": take.TakeID,
		"take_sha256": take.SHA256, "look_reproducibility": look, "quality_profile": quality, "routes": routes,
		"awaiting_l1_release": plan.AwaitL1Release}, nil
}
