package main

// Private Remote Control adapter: converts engine-neutral glTF 2.0 Y-up
// right-handed metric/quaternion/photometric commands into UE5 left-handed
// Z-up centimetre space for the in-Pod Remote Control endpoint (:30010), and
// converts runtime samples back. UE-native units never leave this file: the
// Take Log and the control-plane ledger stay engine neutral.
//
// Axis contract "vf-ue-axis/v1" (the Cook importer must use the same):
//
//	UE.X (forward) = -glTF.Z,  UE.Y (right) = +glTF.X,  UE.Z (up) = +glTF.Y,
//	UE centimetres = metres * 100.
//
// glTF cameras/lights look down local -Z; under this mapping that axis lands
// on UE local +X, so no extra per-actor correction is needed.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const StageAxisContract = "vf-ue-axis/v1"

// stageAxis is M with ue = M * gltf.
var stageAxis = [3][3]float64{{0, 0, -1}, {1, 0, 0}, {0, 1, 0}}

func mulMat3(a, b [3][3]float64) [3][3]float64 {
	var r [3][3]float64
	for i := 0; i < 3; i++ {
		for j := 0; j < 3; j++ {
			for k := 0; k < 3; k++ {
				r[i][j] += a[i][k] * b[k][j]
			}
		}
	}
	return r
}

func transpose3(a [3][3]float64) [3][3]float64 {
	var r [3][3]float64
	for i := 0; i < 3; i++ {
		for j := 0; j < 3; j++ {
			r[i][j] = a[j][i]
		}
	}
	return r
}

func mulMatVec(a [3][3]float64, v [3]float64) [3]float64 {
	return [3]float64{
		a[0][0]*v[0] + a[0][1]*v[1] + a[0][2]*v[2],
		a[1][0]*v[0] + a[1][1]*v[1] + a[1][2]*v[2],
		a[2][0]*v[0] + a[2][1]*v[1] + a[2][2]*v[2],
	}
}

func normalizeQuat(q [4]float64) [4]float64 {
	n := math.Sqrt(q[0]*q[0] + q[1]*q[1] + q[2]*q[2] + q[3]*q[3])
	if n == 0 {
		return [4]float64{0, 0, 0, 1}
	}
	return [4]float64{q[0] / n, q[1] / n, q[2] / n, q[3] / n}
}

// quatToMat converts an xyzw unit quaternion to a rotation matrix.
func quatToMat(q [4]float64) [3][3]float64 {
	q = normalizeQuat(q)
	x, y, z, w := q[0], q[1], q[2], q[3]
	return [3][3]float64{
		{1 - 2*(y*y+z*z), 2 * (x*y - z*w), 2 * (x*z + y*w)},
		{2 * (x*y + z*w), 1 - 2*(x*x+z*z), 2 * (y*z - x*w)},
		{2 * (x*z - y*w), 2 * (y*z + x*w), 1 - 2*(x*x+y*y)},
	}
}

// matToQuat converts a rotation matrix to an xyzw quaternion with w >= 0.
func matToQuat(m [3][3]float64) [4]float64 {
	tr := m[0][0] + m[1][1] + m[2][2]
	var q [4]float64
	switch {
	case tr > 0:
		s := math.Sqrt(tr+1) * 2
		q = [4]float64{(m[2][1] - m[1][2]) / s, (m[0][2] - m[2][0]) / s, (m[1][0] - m[0][1]) / s, 0.25 * s}
	case m[0][0] > m[1][1] && m[0][0] > m[2][2]:
		s := math.Sqrt(1+m[0][0]-m[1][1]-m[2][2]) * 2
		q = [4]float64{0.25 * s, (m[0][1] + m[1][0]) / s, (m[0][2] + m[2][0]) / s, (m[2][1] - m[1][2]) / s}
	case m[1][1] > m[2][2]:
		s := math.Sqrt(1+m[1][1]-m[0][0]-m[2][2]) * 2
		q = [4]float64{(m[0][1] + m[1][0]) / s, 0.25 * s, (m[1][2] + m[2][1]) / s, (m[0][2] - m[2][0]) / s}
	default:
		s := math.Sqrt(1+m[2][2]-m[0][0]-m[1][1]) * 2
		q = [4]float64{(m[0][2] + m[2][0]) / s, (m[1][2] + m[2][1]) / s, 0.25 * s, (m[1][0] - m[0][1]) / s}
	}
	q = normalizeQuat(q)
	if q[3] < 0 {
		q = [4]float64{-q[0], -q[1], -q[2], -q[3]}
	}
	return q
}

// GLTFToUEPosition converts metres (glTF) to UE centimetres.
func GLTFToUEPosition(p [3]float64) [3]float64 {
	v := mulMatVec(stageAxis, p)
	return [3]float64{v[0] * 100, v[1] * 100, v[2] * 100}
}

// UEToGLTFPosition converts UE centimetres back to glTF metres.
func UEToGLTFPosition(p [3]float64) [3]float64 {
	v := mulMatVec(transpose3(stageAxis), p)
	return [3]float64{v[0] / 100, v[1] / 100, v[2] / 100}
}

// GLTFToUERotation conjugates the rotation into UE basis: R_ue = M R M^T.
func GLTFToUERotation(q [4]float64) [4]float64 {
	return matToQuat(mulMat3(mulMat3(stageAxis, quatToMat(q)), transpose3(stageAxis)))
}

// UEToGLTFRotation is the inverse conjugation.
func UEToGLTFRotation(q [4]float64) [4]float64 {
	return matToQuat(mulMat3(mulMat3(transpose3(stageAxis), quatToMat(q)), stageAxis))
}

// HorizontalFOV returns the horizontal field of view for sensor_fit HORIZONTAL.
func HorizontalFOV(sensorWidthMM, focalLengthMM float64) float64 {
	return 2 * math.Atan(sensorWidthMM/(2*focalLengthMM))
}

func ueIntensityUnit(unit string) (string, error) {
	switch unit {
	case "lux":
		return "Lux", nil
	case "cd":
		return "Candelas", nil
	case "lm":
		return "Lumens", nil
	}
	return "", fmt.Errorf("unknown photometric unit %q", unit)
}

// UE wire payloads (only constructed here).
type ueLight struct {
	LightID          string     `json:"LightId"`
	LocationCM       [3]float64 `json:"LocationCm"`
	RotationQuat     [4]float64 `json:"RotationQuatXYZW"`
	Intensity        float64    `json:"Intensity"`
	IntensityUnits   string     `json:"IntensityUnits"`
	TemperatureK     float64    `json:"TemperatureK"`
	UseTemperature   bool       `json:"bUseTemperature"`
	LinearColor      [3]float64 `json:"LinearColor"`
	Visible          bool       `json:"bVisible"`
	StartFrameOffset int64      `json:"StartFrameOffset,omitempty"`
}

type ueCamera struct {
	CameraID       string     `json:"CameraId,omitempty"`
	LocationCM     [3]float64 `json:"LocationCm"`
	RotationQuat   [4]float64 `json:"RotationQuatXYZW"`
	SensorWidthMM  float64    `json:"SensorWidthMm"`
	SensorHeightMM float64    `json:"SensorHeightMm"`
	FocalLengthMM  float64    `json:"FocalLengthMm"`
	ClipNearCM     float64    `json:"ClipNearCm"`
	ClipFarCM      float64    `json:"ClipFarCm"`
	Transition     string     `json:"Transition"`
}

type ueEnhancer struct {
	Mode             string  `json:"Mode"`
	Passes           int     `json:"Passes"`
	Intensity        float64 `json:"Intensity"`
	LocalTone        float64 `json:"LocalTone"`
	LocalStructure   float64 `json:"LocalStructure"`
	SplitX           float64 `json:"SplitX"`
	Transport        string  `json:"Transport"`
	WorkerGeneration int64   `json:"WorkerGeneration"`
	Recover          bool    `json:"bRecover"`
}

type ueCommand struct {
	AxisContract      string      `json:"AxisContract"`
	SessionGeneration int64       `json:"SessionGeneration"`
	CommandSeq        int64       `json:"CommandSeq"`
	Kind              string      `json:"Kind"`
	HistoryReset      bool        `json:"bHistoryReset"`
	Lights            []ueLight   `json:"Lights,omitempty"`
	LockLights        []string    `json:"LockLights,omitempty"`
	DurationFrames    int64       `json:"DurationFrames,omitempty"`
	FPS               int         `json:"Fps,omitempty"`
	Camera            *ueCamera   `json:"Camera,omitempty"`
	Enhancer          *ueEnhancer `json:"Enhancer,omitempty"`
}

// StageLightCue is one engine-neutral light state change (sequence step).
type StageLightCue struct {
	FrameOffset int64           `json:"frame_offset"`
	Light       StageLightState `json:"light"`
}

// StageRuntimeCommand is the engine-neutral command handed to the adapter.
type StageRuntimeCommand struct {
	SessionGeneration int64             `json:"session_generation"`
	CommandSeq        int64             `json:"command_seq"`
	Kind              string            `json:"kind"`
	HistoryReset      bool              `json:"history_reset"`
	Lights            []StageLightCue   `json:"lights,omitempty"`
	LockLights        []string          `json:"lock_lights,omitempty"`
	DurationFrames    int64             `json:"duration_frames,omitempty"`
	FPS               int               `json:"fps,omitempty"`
	Camera            *StageCameraState `json:"camera,omitempty"`
	Transition        string            `json:"transition,omitempty"`
	Enhancer          *EnhancerSpec     `json:"enhancer,omitempty"`
	WorkerGeneration  int64             `json:"worker_generation,omitempty"`
	Recover           bool              `json:"recover,omitempty"`
}

// StageAppliedReceipt is the runtime proof of application.
type StageAppliedReceipt struct {
	AppliedFrameID    int64 `json:"applied_frame_id"`
	CommandSeq        int64 `json:"command_seq"`
	SessionGeneration int64 `json:"session_generation"`
	Duplicate         bool  `json:"duplicate"`
}

// StageRuntimeIdentity is reported by the in-Pod stage-supervisor.
type StageRuntimeIdentity struct {
	ProtocolVersion    string         `json:"protocol_version"`
	Ready              bool           `json:"ready"`
	NodeUID            string         `json:"node_uid"`
	PodUID             string         `json:"pod_uid"`
	ContainerID        string         `json:"container_id"`
	BootID             string         `json:"boot_id"`
	GPUUUIDs           []string       `json:"gpu_uuids"`
	ExitCode           *int           `json:"exit_code,omitempty"`
	ImageDigest        string         `json:"image_digest,omitempty"`
	CookManifestSHA256 string         `json:"cook_manifest_sha256,omitempty"`
	RTCConfig          map[string]any `json:"rtc_config,omitempty"`
	Enhancer           struct {
		Available           bool     `json:"available"`
		SupportedTransports []string `json:"supported_transports"`
		ActiveTransport     string   `json:"active_transport"`
		RuntimeVersion      string   `json:"runtime_version"`
		Preset              string   `json:"preset"`
		Reason              string   `json:"reason,omitempty"`
	} `json:"enhancer"`
}

// StageRuntimeEvent is a supervisor/frame-bus event.
type WalkStop struct {
	SessionID      string     `json:"session_id"`
	SeatGeneration int64      `json:"seat_generation"`
	CameraID       string     `json:"camera_id"`
	Location       [3]float64 `json:"location_cm"`
	Rotation       [4]float64 `json:"rotation_quat_xyzw"`
}
type StageRuntimeEvent struct {
	Walk             *WalkStop `json:"walk,omitempty"`
	Seq              int64     `json:"seq"`
	Type             string    `json:"type"`
	FrameID          int64     `json:"frame_id"`
	Reason           string    `json:"reason,omitempty"`
	FromMode         string    `json:"from_mode,omitempty"`
	ActiveMode       string    `json:"active_mode,omitempty"`
	WorkerGeneration int64     `json:"worker_generation,omitempty"`
	ExitCode         *int      `json:"exit_code,omitempty"`
}

// StageTelemetry is the 240-frame four-stage frame-time window.
type StageTelemetry struct {
	Window        int     `json:"window"`
	FPS           float64 `json:"fps"`
	P50MS         float64 `json:"p50_ms"`
	P99MS         float64 `json:"p99_ms"`
	UEGPUMS       float64 `json:"ue_gpu_ms"`
	EnhancerGPUMS float64 `json:"enhancer_gpu_ms"`
	BusWaitMS     float64 `json:"bus_wait_ms"`
	EncodeMS      float64 `json:"encode_ms"`
	LastFrameID   int64   `json:"last_frame_id"`
}

// StageCameraSample is one engine-neutral recorded camera frame.
type StageCameraSample struct {
	FrameID        int64      `json:"frame_id"`
	TimestampUS    int64      `json:"timestamp_us"`
	PositionM      [3]float64 `json:"position_m"`
	RotationXYZW   [4]float64 `json:"rotation_xyzw"`
	SensorWidthMM  float64    `json:"sensor_width_mm"`
	SensorHeightMM float64    `json:"sensor_height_mm"`
	FocalLengthMM  float64    `json:"focal_length_mm"`
	ClipNearM      float64    `json:"clip_near_m"`
	ClipFarM       float64    `json:"clip_far_m"`
	HistoryReset   bool       `json:"history_reset"`
	// LightsApplied lists light cues that first showed on this frame, as the runtime measured
	// them (Remote Control lands one call per engine tick, so cues show after their nominal frame).
	LightsApplied []StageLightApplied `json:"lights_applied,omitempty"`
}

// StageLightApplied is one light cue as it actually showed up in the engine.
type StageLightApplied struct {
	CommandSeq int64  `json:"command_seq"`
	LightID    string `json:"light_id"`
}

// StageRuntimeClient is the in-Pod runtime surface used by the control plane.
type StageRuntimeClient interface {
	Start(context.Context, StageSession, string) error
	Identity(ctx context.Context) (StageRuntimeIdentity, error)
	Events(ctx context.Context, after int64) ([]StageRuntimeEvent, error)
	Telemetry(ctx context.Context) (StageTelemetry, error)
	Apply(ctx context.Context, cmd StageRuntimeCommand) (StageAppliedReceipt, error)
	CameraSamples(ctx context.Context, generation, startFrame, endFrame int64) ([]StageCameraSample, error)
	SetSplitX(ctx context.Context, generation, seatGeneration, seq int64, x float64) error
	// TransferSeat moves the runtime's DataChannel authority to the new director at exactly the
	// control plane's seat_generation (A23), so both sides agree on which messages are current.
	TransferSeat(ctx context.Context, sessionID, toUserID string, seatGeneration int64) error
}

func (h *HTTPStageRuntime) Start(ctx context.Context, s StageSession, gpuUUID string) error {
	if len(s.Control.CookCacheKey) != 64 || len(s.Control.CookManifest) != 64 {
		return errors.New("missing Cook receipt")
	}
	body := map[string]any{
		"session_id": s.SessionID, "session_generation": s.Generation, "leased_gpu_uuid": gpuUUID,
		"lease_id": s.LeaseID, "fencing_token": s.FencingToken, "director_user_id": s.Control.Seat.DirectorUserID,
		"dlc_cache_key": s.Control.CookCacheKey, "manifest_sha256": s.Control.CookManifest,
	}
	// The pose the Cook spawned the view at, so per-frame camera samples are known from frame 0
	// (later poses come from applied set_camera commands, keyed by the stamped command_seq).
	if c := s.Control.Camera; c.SensorWidthMM > 0 && c.FocalLengthMM > 0 {
		if len(s.Control.Collision) > 0 {
			body["collision"] = s.Control.Collision
		}
		body["initial_camera"] = ueCamera{CameraID: c.CameraID, LocationCM: GLTFToUEPosition(c.PositionM), RotationQuat: GLTFToUERotation(c.RotationXYZW),
			SensorWidthMM: c.SensorWidthMM, SensorHeightMM: c.SensorHeightMM, FocalLengthMM: c.FocalLengthMM,
			ClipNearCM: c.ClipNearM * 100, ClipFarCM: c.ClipFarM * 100, Transition: "cut"}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.supervisorURL+"/internal/v1/stage/start", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	startClient := *h.client
	startClient.Timeout = 2 * time.Minute
	resp, err := startClient.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", errDependency, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("runtime start returned HTTP %d%s", resp.StatusCode, runtimeErrorDetail(resp.Body))
	}
	var receipt struct {
		SessionID  string `json:"session_id"`
		Generation int64  `json:"session_generation"`
		Manifest   string `json:"manifest_sha256"`
		LoadedMap  string `json:"loaded_map"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&receipt); err != nil {
		return err
	}
	if receipt.SessionID != s.SessionID || receipt.Generation != s.Generation || receipt.Manifest != s.Control.CookManifest || !strings.HasPrefix(receipt.LoadedMap, "/StagePkg_") || !strings.HasSuffix(receipt.LoadedMap, "_"+s.Control.CookCacheKey[:12]+"/Stage") {
		return errors.New("runtime did not confirm session DLC")
	}
	return nil
}

// buildUECommand converts an engine-neutral command into the UE wire payload.
func buildUECommand(cmd StageRuntimeCommand) (ueCommand, error) {
	out := ueCommand{AxisContract: StageAxisContract, SessionGeneration: cmd.SessionGeneration, CommandSeq: cmd.CommandSeq, Kind: cmd.Kind, HistoryReset: cmd.HistoryReset, LockLights: cmd.LockLights, DurationFrames: cmd.DurationFrames, FPS: cmd.FPS}
	for _, cue := range cmd.Lights {
		unit, err := ueIntensityUnit(cue.Light.Unit)
		if err != nil {
			return ueCommand{}, err
		}
		out.Lights = append(out.Lights, ueLight{
			LightID:          cue.Light.LightID,
			LocationCM:       GLTFToUEPosition(cue.Light.PositionM),
			RotationQuat:     GLTFToUERotation(cue.Light.RotationXYZW),
			Intensity:        cue.Light.Intensity,
			IntensityUnits:   unit,
			TemperatureK:     cue.Light.Kelvin,
			UseTemperature:   true,
			LinearColor:      cue.Light.TintRGB,
			Visible:          cue.Light.Enabled,
			StartFrameOffset: cue.FrameOffset,
		})
	}
	if cmd.Camera != nil {
		transition := cmd.Transition
		if transition == "" {
			transition = "cut"
		}
		out.Camera = &ueCamera{
			CameraID: cmd.Camera.CameraID, LocationCM: GLTFToUEPosition(cmd.Camera.PositionM), RotationQuat: GLTFToUERotation(cmd.Camera.RotationXYZW),
			SensorWidthMM: cmd.Camera.SensorWidthMM, SensorHeightMM: cmd.Camera.SensorHeightMM, FocalLengthMM: cmd.Camera.FocalLengthMM,
			ClipNearCM: cmd.Camera.ClipNearM * 100, ClipFarCM: cmd.Camera.ClipFarM * 100, Transition: transition,
		}
	}
	if cmd.Enhancer != nil {
		transport := cmd.Enhancer.Transport
		if transport == "" {
			transport = "e1"
		}
		out.Enhancer = &ueEnhancer{Mode: cmd.Enhancer.Mode, Passes: cmd.Enhancer.Passes, Intensity: cmd.Enhancer.Intensity, LocalTone: cmd.Enhancer.LocalTone, LocalStructure: cmd.Enhancer.LocalStructure, SplitX: cmd.Enhancer.SplitX, Transport: transport, WorkerGeneration: cmd.WorkerGeneration, Recover: cmd.Recover}
	}
	return out, nil
}

// HTTPStageRuntime implements StageRuntimeClient against the in-Pod
// stage-supervisor (identity/events/telemetry/samples/split-x) and the UE5
// Remote Control web server (:30010, PUT /remote/object/call).
type HTTPStageRuntime struct {
	supervisorURL string
	rcURL         string
	objectPath    string
	client        *http.Client
}

const DefaultStageRCObjectPath = "/Script/VFFrameBusExporter.Default__VFStageRemoteControl"

func NewHTTPStageRuntime(supervisorURL, rcURL, objectPath, caFile string) (*HTTPStageRuntime, error) {
	sup := strings.TrimRight(strings.TrimSpace(supervisorURL), "/")
	rc := strings.TrimRight(strings.TrimSpace(rcURL), "/")
	if sup == "" && rc == "" {
		return nil, nil
	}
	for _, raw := range []string{sup, rc} {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, errors.New("invalid world-stage-ue5 runtime URL")
		}
	}
	if strings.TrimSpace(objectPath) == "" {
		objectPath = DefaultStageRCObjectPath
	}
	client, err := newHTTPClientWithCA(caFile, 5*time.Second)
	if err != nil {
		return nil, err
	}
	// Keep-alive pool sized for low-latency serial RC commands.
	if tr, ok := client.Transport.(*http.Transport); ok {
		tr.MaxIdleConnsPerHost = 8
		tr.IdleConnTimeout = 90 * time.Second
	}
	return &HTTPStageRuntime{supervisorURL: sup, rcURL: rc, objectPath: objectPath, client: client}, nil
}

func (h *HTTPStageRuntime) getJSON(ctx context.Context, path string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.supervisorURL+path, nil)
	if err != nil {
		return err
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", errDependency, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: runtime returned HTTP %d", errDependency, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(dst)
}

func (h *HTTPStageRuntime) Identity(ctx context.Context) (StageRuntimeIdentity, error) {
	var out StageRuntimeIdentity
	err := h.getJSON(ctx, "/internal/v1/stage/identity", &out)
	return out, err
}

func (h *HTTPStageRuntime) Events(ctx context.Context, after int64) ([]StageRuntimeEvent, error) {
	var out struct {
		Events []StageRuntimeEvent `json:"events"`
	}
	err := h.getJSON(ctx, "/internal/v1/stage/events?after="+strconv.FormatInt(after, 10), &out)
	return out.Events, err
}

func (h *HTTPStageRuntime) Telemetry(ctx context.Context) (StageTelemetry, error) {
	var out StageTelemetry
	err := h.getJSON(ctx, "/internal/v1/stage/telemetry", &out)
	return out, err
}

func (h *HTTPStageRuntime) CameraSamples(ctx context.Context, generation, startFrame, endFrame int64) ([]StageCameraSample, error) {
	var out struct {
		Samples []struct {
			FrameID        int64      `json:"frame_id"`
			TimestampUS    int64      `json:"timestamp_us"`
			LocationCM     [3]float64 `json:"location_cm"`
			RotationQuat   [4]float64 `json:"rotation_quat_xyzw"`
			SensorWidthMM  float64    `json:"sensor_width_mm"`
			SensorHeightMM float64    `json:"sensor_height_mm"`
			FocalLengthMM  float64    `json:"focal_length_mm"`
			ClipNearCM     float64    `json:"clip_near_cm"`
			ClipFarCM      float64    `json:"clip_far_cm"`
			HistoryReset   bool       `json:"history_reset"`
		} `json:"samples"`
		LightApplied []struct {
			CommandSeq int64  `json:"command_seq"`
			LightID    string `json:"light_id"`
			FrameID    int64  `json:"frame_id"`
		} `json:"light_applied"`
	}
	q := fmt.Sprintf("/internal/v1/stage/camera-samples?generation=%d&from=%d&to=%d", generation, startFrame, endFrame)
	if err := h.getJSON(ctx, q, &out); err != nil {
		return nil, err
	}
	samples := make([]StageCameraSample, 0, len(out.Samples))
	for _, s := range out.Samples {
		samples = append(samples, StageCameraSample{
			FrameID: s.FrameID, TimestampUS: s.TimestampUS,
			PositionM: UEToGLTFPosition(s.LocationCM), RotationXYZW: UEToGLTFRotation(s.RotationQuat),
			SensorWidthMM: s.SensorWidthMM, SensorHeightMM: s.SensorHeightMM, FocalLengthMM: s.FocalLengthMM,
			ClipNearM: s.ClipNearCM / 100, ClipFarM: s.ClipFarCM / 100, HistoryReset: s.HistoryReset,
		})
	}
	for _, l := range out.LightApplied {
		for i := range samples {
			if samples[i].FrameID == l.FrameID {
				samples[i].LightsApplied = append(samples[i].LightsApplied, StageLightApplied{CommandSeq: l.CommandSeq, LightID: l.LightID})
			}
		}
	}
	return samples, nil
}

func (h *HTTPStageRuntime) TransferSeat(ctx context.Context, sessionID, toUserID string, seatGeneration int64) error {
	raw, _ := json.Marshal(map[string]any{"session_id": sessionID, "new_director_user_id": toUserID, "seat_generation": seatGeneration})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.supervisorURL+"/internal/v1/stage/seat/transfer", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", errDependency, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: seat transfer returned HTTP %d", errDependency, resp.StatusCode)
	}
	return nil
}

func (h *HTTPStageRuntime) SetSplitX(ctx context.Context, generation, seatGeneration, seq int64, x float64) error {
	raw, _ := json.Marshal(map[string]any{"session_generation": generation, "seat_generation": seatGeneration, "seq": seq, "x": x})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.supervisorURL+"/internal/v1/stage/split-x", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", errDependency, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("%w: split-x returned HTTP %d", errDependency, resp.StatusCode)
	}
	return nil
}

// Apply issues one Remote Control call and returns the runtime's receipt.
func (h *HTTPStageRuntime) Apply(ctx context.Context, cmd StageRuntimeCommand) (StageAppliedReceipt, error) {
	payload, err := buildUECommand(cmd)
	if err != nil {
		return StageAppliedReceipt{}, err
	}
	inner, err := json.Marshal(payload)
	if err != nil {
		return StageAppliedReceipt{}, err
	}
	body, _ := json.Marshal(map[string]any{
		"objectPath":          h.objectPath,
		"functionName":        "ApplyStageCommand",
		"parameters":          map[string]any{"PayloadJson": string(inner)},
		"generateTransaction": false,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, h.rcURL+"/remote/object/call", bytes.NewReader(body))
	if err != nil {
		return StageAppliedReceipt{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.client.Do(req)
	if err != nil {
		return StageAppliedReceipt{}, fmt.Errorf("%w: %v", errDependency, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return StageAppliedReceipt{}, fmt.Errorf("%w: remote control returned HTTP %d", errDependency, resp.StatusCode)
	}
	var rc struct {
		ReturnValue string `json:"ReturnValue"`
	}
	if err := json.Unmarshal(raw, &rc); err != nil || rc.ReturnValue == "" {
		return StageAppliedReceipt{}, fmt.Errorf("%w: malformed remote control receipt", errDependency)
	}
	var receipt StageAppliedReceipt
	if err := json.Unmarshal([]byte(rc.ReturnValue), &receipt); err != nil {
		return StageAppliedReceipt{}, fmt.Errorf("%w: malformed applied receipt", errDependency)
	}
	return receipt, nil
}

var _ StageRuntimeClient = (*HTTPStageRuntime)(nil)

// runtimeErrorDetail extracts the runtime's {"detail":{"code","message"}} (or a
// string detail) as a short, single-line suffix for the session failure reason.
func runtimeErrorDetail(body io.Reader) string {
	raw, _ := io.ReadAll(io.LimitReader(body, 8<<10))
	var parsed struct {
		Detail json.RawMessage `json:"detail"`
	}
	if json.Unmarshal(raw, &parsed) != nil || len(parsed.Detail) == 0 {
		return ""
	}
	var detail struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	text := ""
	if json.Unmarshal(parsed.Detail, &detail) == nil && (detail.Code != "" || detail.Message != "") {
		text = strings.TrimSpace(detail.Code + " " + detail.Message)
	} else {
		var plain string
		if json.Unmarshal(parsed.Detail, &plain) != nil {
			return ""
		}
		text = plain
	}
	text = strings.Join(strings.Fields(text), " ")
	if r := []rune(text); len(r) > 240 {
		text = string(r[:240]) + "..."
	}
	if text == "" {
		return ""
	}
	return ": " + text
}
