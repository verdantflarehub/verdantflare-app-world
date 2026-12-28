package main

// Engine-neutral metric Take Log (design §6, §6.1; acceptance S6).
//
// The Take Log contains only glTF 2.0 Y-up right-handed metres, unit
// quaternions, sensor/FOV optics, photometric cd/lm/lux, manual EV100 and the
// actually applied enhancer track (never split_x, never the requested-but-not
// applied mode). It is serialized with RFC 8785 canonical JSON, hashed with
// SHA-256, uploaded to Artifact, read back and verified before the ledger row
// becomes sealed. A retry with the same idempotency key resumes the same take.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"sort"
	"strings"

	"github.com/cyberphone/json-canonicalization/go/src/webpki.org/jsoncanonicalizer"
	"github.com/google/uuid"
)

const (
	TakeLogSchemaVersion = "take-log/v1"
	LookRawCycles        = "l2_raw_cycles"
	LookCyclesPlusDLSS5  = "l2_cycles_plus_dlss5"
	maxTakeFrames        = 24 * 60 * 10
	takeFPS              = 24
)

type takeCoordinateSystem struct {
	Convention string `json:"convention"`
	Up         string `json:"up"`
	Handedness string `json:"handedness"`
	Unit       string `json:"unit"`
	Rotation   string `json:"rotation"`
}

type takeProvenance struct {
	SetRevisionID      string `json:"set_revision_id"`
	StageRigSHA256     string `json:"stage_rig_sha256"`
	SceneGLBSHA256     string `json:"scene_glb_sha256"`
	CookManifestSHA256 string `json:"cook_manifest_sha256,omitempty"`
	BasePackage        string `json:"base_package,omitempty"`
	RuntimeImage       string `json:"runtime_image_digest,omitempty"`
	NGXRuntimeVersion  string `json:"ngx_runtime_version"`
	Preset             string `json:"preset"`
	SessionGeneration  int64  `json:"session_generation"`
	FirstCommandSeq    int64  `json:"first_command_seq"`
	LastCommandSeq     int64  `json:"last_command_seq"`
}

type takeColor struct {
	WorkingSpace  string  `json:"working_space"`
	ViewTransform string  `json:"view_transform"`
	ManualEV100   float64 `json:"manual_ev100"`
}

type takeCameraFrame struct {
	FrameID          int64      `json:"frame_id"`
	TimestampUS      int64      `json:"timestamp_us"`
	PositionM        [3]float64 `json:"position_m"`
	RotationXYZW     [4]float64 `json:"rotation_xyzw"`
	SensorWidthMM    float64    `json:"sensor_width_mm"`
	SensorHeightMM   float64    `json:"sensor_height_mm"`
	FocalLengthMM    float64    `json:"focal_length_mm"`
	SensorFit        string     `json:"sensor_fit"`
	HorizontalFOVRad float64    `json:"horizontal_fov_rad"`
	ClipNearM        float64    `json:"clip_near_m"`
	ClipFarM         float64    `json:"clip_far_m"`
	HistoryReset     bool       `json:"history_reset"`
}

type takeLightPhotometry struct {
	Unit  string  `json:"unit"`
	Value float64 `json:"value"`
}

type takeLightEvent struct {
	FrameID      int64               `json:"frame_id"`
	LightID      string              `json:"light_id"`
	Kind         string              `json:"kind"`
	PositionM    [3]float64          `json:"position_m"`
	RotationXYZW [4]float64          `json:"rotation_xyzw"`
	Photometry   takeLightPhotometry `json:"photometry"`
	Kelvin       float64             `json:"kelvin"`
	RGB          [3]float64          `json:"rgb"`
	Enabled      bool                `json:"enabled"`
	CommandSeq   int64               `json:"command_seq"`
}

type takeEnhancerEvent struct {
	FrameID         int64   `json:"frame_id"`
	Enabled         bool    `json:"enabled"`
	ActiveMode      string  `json:"active_mode"`
	Preset          string  `json:"preset"`
	Passes          int     `json:"passes"`
	Intensity       float64 `json:"intensity"`
	LocalTone       float64 `json:"local_tone"`
	LocalStructure  float64 `json:"local_structure"`
	HistoryReset    bool    `json:"history_reset"`
	AppliedRevision int64   `json:"applied_revision"`
	FallbackReason  string  `json:"fallback_reason,omitempty"`
}

// TakeLog is the sealed document.
type TakeLog struct {
	SchemaVersion       string               `json:"schema_version"`
	TakeID              string               `json:"take_id"`
	SessionID           string               `json:"session_id"`
	OrganizationID      string               `json:"organization_id"`
	ProjectID           string               `json:"project_id"`
	Name                string               `json:"name"`
	FPS                 int                  `json:"fps"`
	StartFrame          int64                `json:"start_frame"`
	EndFrame            int64                `json:"end_frame"`
	FrameCount          int64                `json:"frame_count"`
	CoordinateSystem    takeCoordinateSystem `json:"coordinate_system"`
	Color               takeColor            `json:"color"`
	Provenance          takeProvenance       `json:"provenance"`
	CameraTrack         []takeCameraFrame    `json:"camera_track"`
	LightTrack          []takeLightEvent     `json:"light_track"`
	EnhancerTrack       []takeEnhancerEvent  `json:"enhancer_track"`
	LookReproducibility string               `json:"look_reproducibility"`
}

// StageRecordTakeRequest is the world.stage.record_take input.
type StageRecordTakeRequest struct {
	Name                string `json:"name"`
	StartFrame          *int64 `json:"start_frame,omitempty"`
	EndFrame            *int64 `json:"end_frame,omitempty"`
	LookReproducibility string `json:"look_reproducibility,omitempty"`
	IdempotencyKey      string `json:"idempotency_key"`
}

// RecordTake builds, seals and returns an immutable Take.
func (cp *StageControlPlane) RecordTake(ctx context.Context, auth Authority, projectID, sessionID string, req StageRecordTakeRequest) (StageTake, error) {
	if err := cp.authorize(ctx, auth, projectID, true); err != nil {
		return StageTake{}, err
	}
	if e := validStageKey("idempotency_key", req.IdempotencyKey); e != nil {
		return StageTake{}, e
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > 200 {
		return StageTake{}, stageFieldErr(http.StatusBadRequest, "INVALID_ARGUMENT", "name", "must be 1..200 characters")
	}
	if req.LookReproducibility != "" && req.LookReproducibility != LookRawCycles && req.LookReproducibility != LookCyclesPlusDLSS5 {
		return StageTake{}, stageFieldErr(http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "look_reproducibility", "must be l2_raw_cycles|l2_cycles_plus_dlss5")
	}
	reqDigest, _, err := canonicalDigest(map[string]any{"name": name, "start_frame": req.StartFrame, "end_frame": req.EndFrame, "look_reproducibility": req.LookReproducibility})
	if err != nil {
		return StageTake{}, err
	}
	// Resume an existing take (lost response, crash between upload and seal).
	if ex, err := cp.Store.GetTakeByKey(ctx, auth.OrganizationID, projectID, sessionID, req.IdempotencyKey); err == nil {
		if ex.RequestDigest != reqDigest {
			return StageTake{}, errStageIdemConflict
		}
		return cp.finishTake(ctx, auth, ex)
	} else if !errors.Is(err, errStageNotFound) {
		return StageTake{}, err
	}
	s, err := cp.Store.GetSession(ctx, auth.OrganizationID, projectID, sessionID)
	if err != nil {
		return StageTake{}, err
	}
	if err := requireStreaming(&s); err != nil {
		return StageTake{}, err
	}
	if cp.target(s).Runtime == nil || cp.Artifacts == nil {
		return StageTake{}, stageErr(http.StatusServiceUnavailable, "DEPENDENCY_UNAVAILABLE", "runtime or artifact service unavailable")
	}
	end := s.Control.LastFrameID
	if req.EndFrame != nil {
		end = *req.EndFrame
	} else if t, err := cp.target(s).Runtime.Telemetry(ctx); err == nil && t.LastFrameID > end {
		end = t.LastFrameID
	}
	start := end - 10*takeFPS + 1
	if start < 0 {
		start = 0
	}
	if req.StartFrame != nil {
		start = *req.StartFrame
	}
	if start < 0 || end < start || end-start+1 > maxTakeFrames {
		return StageTake{}, stageFieldErr(http.StatusUnprocessableEntity, "INVALID_TAKE_WINDOW", "end_frame", "window must satisfy 0 <= start <= end and at most %d frames", maxTakeFrames)
	}
	commands, err := cp.Store.ListCommands(ctx, auth.OrganizationID, projectID, sessionID)
	if err != nil {
		return StageTake{}, err
	}
	samples, err := cp.target(s).Runtime.CameraSamples(ctx, s.Generation, start, end)
	if err != nil {
		return StageTake{}, stageErr(http.StatusServiceUnavailable, "RUNTIME_UNAVAILABLE", "camera samples unavailable")
	}
	takeID := "take_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	doc, e := buildTakeLog(s, commands, samples, takeID, name, start, end, req.LookReproducibility, cp.BasePackage)
	if e != nil {
		return StageTake{}, e
	}
	payload, err := canonicalTakeBytes(doc)
	if err != nil {
		return StageTake{}, err
	}
	writeID, err := uuid.NewV7()
	if err != nil {
		return StageTake{}, err
	}
	take := StageTake{OrganizationID: auth.OrganizationID, ProjectID: projectID, SessionID: sessionID, TakeID: takeID, IdempotencyKey: req.IdempotencyKey,
		RequestDigest: reqDigest, Name: name, State: "sealing", StartFrame: start, EndFrame: end, LookReproducibility: doc.LookReproducibility,
		WriteID: writeID.String(), Payload: payload, SHA256: sha256Hex(payload), SizeBytes: int64(len(payload))}
	reserved, _, err := cp.Store.ReserveTake(ctx, take, func(n *StageSession) error {
		if err := requireStreaming(n); err != nil {
			return err
		}
		n.LastActivityAt = cp.now()
		return nil
	})
	if err != nil {
		return StageTake{}, err
	}
	if reserved.RequestDigest != reqDigest {
		return StageTake{}, errStageIdemConflict
	}
	return cp.finishTake(ctx, auth, reserved)
}

// takeSampleIndices resamples engine-rate camera samples onto the Take's 24 fps grid by
// timestamp: for each grid instant it keeps the nearest engine frame (never interpolated, so
// every Take frame is a real L1 frame that L2 can be registered against). Samples already at
// or below 24 fps are kept as they are.
func takeSampleIndices(samples []StageCameraSample) []int {
	n := len(samples)
	if n < 2 {
		return []int{0}
	}
	stepUS := 1e6 / float64(takeFPS)
	spanUS := float64(samples[n-1].TimestampUS - samples[0].TimestampUS)
	if spanUS/float64(n-1) >= 0.9*stepUS {
		out := make([]int, n)
		for i := range out {
			out[i] = i
		}
		return out
	}
	var out []int
	j := 0
	for k := 0; float64(k)*stepUS <= spanUS+stepUS/2; k++ {
		target := float64(samples[0].TimestampUS) + float64(k)*stepUS
		for j+1 < n && math.Abs(float64(samples[j+1].TimestampUS)-target) <= math.Abs(float64(samples[j].TimestampUS)-target) {
			j++
		}
		if len(out) == 0 || out[len(out)-1] != j {
			out = append(out, j)
		}
	}
	return out
}

func canonicalTakeBytes(doc any) ([]byte, error) {
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	return jsoncanonicalizer.Transform(raw)
}

// finishTake uploads (idempotently by write_id), reads back and seals.
func (cp *StageControlPlane) finishTake(ctx context.Context, auth Authority, t StageTake) (StageTake, error) {
	switch t.State {
	case "sealed":
		return t, nil
	case "failed":
		return t, stageErr(http.StatusConflict, "TAKE_FAILED", "take %s failed: %s", t.TakeID, t.FailureReason)
	}
	payload, err := jsoncanonicalizer.Transform(t.Payload)
	if err != nil || sha256Hex(payload) != t.SHA256 || int64(len(payload)) != t.SizeBytes {
		_, _ = cp.Store.UpdateTake(ctx, t.OrganizationID, t.ProjectID, t.TakeID, func(n *StageTake) error {
			n.State, n.FailureReason = "failed", "PAYLOAD_HASH_DRIFT"
			return nil
		})
		return StageTake{}, stageErr(http.StatusConflict, "TAKE_HASH_MISMATCH", "persisted take payload no longer matches its sha256")
	}
	receipt, err := cp.Artifacts.UploadImmutable(ctx, auth, t.WriteID, t.ProjectID, "application/json", payload)
	if err != nil {
		return t, stageErr(http.StatusServiceUnavailable, "ARTIFACT_UNAVAILABLE", "take upload pending; retry with the same idempotency_key")
	}
	if receipt.SHA256 != t.SHA256 {
		return t, stageErr(http.StatusBadGateway, "ARTIFACT_HASH_MISMATCH", "artifact reported a different sha256")
	}
	ref := ContentRef{StoreID: receipt.StoreID, ArtifactID: receipt.ArtifactID, VersionID: receipt.VersionID}
	var buf bytes.Buffer
	// Unscoped read: the Take is an org-owned artifact, and Station Artifact only accepts a
	// project scope as a (project_id, project_revision_id) pair.
	if _, err := cp.Artifacts.DownloadContent(ctx, auth, ref, "", "", &buf, t.SizeBytes); err != nil {
		if errors.Is(err, errInvalid) {
			return t, stageErr(http.StatusBadGateway, "ARTIFACT_HASH_MISMATCH", "artifact readback size differs from the sealed take")
		}
		return t, stageErr(http.StatusServiceUnavailable, "ARTIFACT_UNAVAILABLE", "take readback pending; retry with the same idempotency_key")
	}
	if sha256Hex(buf.Bytes()) != t.SHA256 {
		return t, stageErr(http.StatusBadGateway, "ARTIFACT_HASH_MISMATCH", "artifact readback does not match the sealed sha256")
	}
	now := cp.now()
	return cp.Store.UpdateTake(ctx, t.OrganizationID, t.ProjectID, t.TakeID, func(n *StageTake) error {
		if n.State == "sealed" {
			return nil
		}
		n.State = "sealed"
		n.ArtifactStoreID, n.ArtifactID, n.ArtifactVersionID = ref.StoreID, ref.ArtifactID, ref.VersionID
		n.SealedAt = &now
		return nil
	})
}

// enhancerPoint is the effective enhancer state starting at a frame.
type enhancerPoint struct {
	frame    int64
	seq      int64
	spec     EnhancerSpec
	active   string
	revision int64
	reset    bool
	fallback string
}

type lightPoint struct {
	frame int64
	seq   int64
	light StageLightState
}

// buildTakeLog reconstructs per-frame tracks exclusively from applied
// commands (applied_frame_id) and runtime camera samples.
func buildTakeLog(s StageSession, commands []StageCommand, samples []StageCameraSample, takeID, name string, start, end int64, look, basePackage string) (TakeLog, *StageError) {
	sort.Slice(samples, func(i, j int) bool { return samples[i].FrameID < samples[j].FrameID })
	if int64(len(samples)) != end-start+1 {
		return TakeLog{}, stageErr(http.StatusConflict, "TAKE_SAMPLES_INCOMPLETE", "runtime returned %d camera samples for %d frames", len(samples), end-start+1)
	}
	applied := make([]StageCommand, 0, len(commands))
	for _, c := range commands {
		if c.Status == "applied" && c.AppliedFrameID != nil && c.Generation <= s.Generation {
			applied = append(applied, c)
		}
	}
	sort.Slice(applied, func(i, j int) bool {
		if *applied[i].AppliedFrameID != *applied[j].AppliedFrameID {
			return *applied[i].AppliedFrameID < *applied[j].AppliedFrameID
		}
		return applied[i].CommandSeq < applied[j].CommandSeq
	})
	cuts := map[int64]bool{}
	// Frames on which the runtime saw each light cue show up; the nominal frame (applied frame +
	// cue offset) is only a fallback for runtimes that do not report them.
	type cueKey struct {
		seq   int64
		light string
	}
	shown := map[cueKey]int64{}
	for _, smp := range samples {
		for _, la := range smp.LightsApplied {
			if _, ok := shown[cueKey{la.CommandSeq, la.LightID}]; !ok {
				shown[cueKey{la.CommandSeq, la.LightID}] = smp.FrameID
			}
		}
	}
	var lights []lightPoint
	enh := []enhancerPoint{{frame: -1, spec: DefaultEnhancerSpec(), active: "off"}}
	firstSeq, lastSeq := int64(0), int64(0)
	for _, c := range applied {
		frame := *c.AppliedFrameID
		if frame <= end {
			if firstSeq == 0 {
				firstSeq = c.CommandSeq
			}
			lastSeq = c.CommandSeq
		}
		var rc StageRuntimeCommand
		_ = json.Unmarshal(c.Payload, &rc)
		prev := enh[len(enh)-1]
		switch c.Kind {
		case "control_light", "sequence_lights":
			for _, cue := range rc.Lights {
				at := frame + cue.FrameOffset
				if f, ok := shown[cueKey{c.CommandSeq, cue.Light.LightID}]; ok {
					at = f
				}
				lights = append(lights, lightPoint{frame: at, seq: c.CommandSeq, light: cue.Light})
			}
		case "set_camera":
			if rc.HistoryReset {
				cuts[frame] = true
			}
		case "enhancer_set":
			if rc.Enhancer == nil {
				continue
			}
			p := enhancerPoint{frame: frame, seq: c.CommandSeq, spec: *rc.Enhancer, revision: prev.revision + 1, reset: rc.HistoryReset}
			if rc.Recover {
				// Requested recovery is not applied until enhancer.recovered.
				p.active, p.fallback = "off", prev.fallback
			} else if prev.fallback != "" && rc.Enhancer.Mode != "off" {
				p.active, p.fallback = "off", prev.fallback
			} else {
				p.active = rc.Enhancer.Mode
				if rc.Enhancer.Mode == "off" {
					p.fallback = prev.fallback
				}
			}
			enh = append(enh, p)
		case "enhancer_fallback":
			var ev struct {
				Reason string `json:"reason"`
			}
			_ = json.Unmarshal(c.Payload, &ev)
			p := prev
			p.frame, p.seq, p.active, p.fallback, p.reset = frame, c.CommandSeq, "off", ev.Reason, false
			enh = append(enh, p)
		case "enhancer_recover":
			p := prev
			p.frame, p.seq, p.active, p.fallback, p.reset = frame, c.CommandSeq, prev.spec.Mode, "", true
			enh = append(enh, p)
		}
	}
	doc := TakeLog{
		SchemaVersion: TakeLogSchemaVersion, TakeID: takeID, SessionID: s.SessionID, OrganizationID: s.OrganizationID, ProjectID: s.ProjectID,
		Name: name, FPS: takeFPS, StartFrame: start, EndFrame: end, FrameCount: end - start + 1,
		CoordinateSystem: takeCoordinateSystem{Convention: "glTF 2.0", Up: "+Y", Handedness: "right", Unit: "meter", Rotation: "unit_quaternion_xyzw"},
		Color:            takeColor{WorkingSpace: s.Control.Rig.WorkingSpace, ViewTransform: s.Control.Rig.ViewTransform, ManualEV100: s.Control.Rig.ManualEV100},
		Provenance: takeProvenance{SetRevisionID: s.SetRevisionID, StageRigSHA256: s.Control.Rig.RigSHA256, SceneGLBSHA256: s.Control.Rig.SceneGLBSHA256,
			CookManifestSHA256: s.Control.CookManifest, BasePackage: basePackage, RuntimeImage: s.Control.RuntimeImage,
			NGXRuntimeVersion: s.Control.Enhancer.Capabilities.RuntimeVersion, Preset: StagePreset, SessionGeneration: s.Generation, FirstCommandSeq: firstSeq, LastCommandSeq: lastSeq},
		CameraTrack: []takeCameraFrame{}, LightTrack: []takeLightEvent{}, EnhancerTrack: []takeEnhancerEvent{},
	}
	t0 := samples[0].TimestampUS
	keep := takeSampleIndices(samples)
	pick := 0
	pendingCut := false
	for i, smp := range samples {
		if smp.FrameID != start+int64(i) {
			return TakeLog{}, stageErr(http.StatusConflict, "TAKE_SAMPLES_INCOMPLETE", "camera samples are not contiguous at frame %d", start+int64(i))
		}
		if i > 0 && smp.TimestampUS <= samples[i-1].TimestampUS {
			return TakeLog{}, stageErr(http.StatusConflict, "TAKE_SAMPLES_INVALID", "camera timestamps must be strictly increasing")
		}
		vals := []float64{smp.SensorWidthMM, smp.SensorHeightMM, smp.FocalLengthMM, smp.ClipNearM, smp.ClipFarM}
		vals = append(vals, smp.PositionM[:]...)
		vals = append(vals, smp.RotationXYZW[:]...)
		for _, v := range vals {
			if !finite(v) {
				return TakeLog{}, stageErr(http.StatusConflict, "TAKE_SAMPLES_INVALID", "non-finite camera sample at frame %d", smp.FrameID)
			}
		}
		if smp.SensorWidthMM <= 0 || smp.SensorHeightMM <= 0 || smp.FocalLengthMM <= 0 {
			return TakeLog{}, stageErr(http.StatusConflict, "TAKE_SAMPLES_INVALID", "non-physical optics at frame %d", smp.FrameID)
		}
		// A cut on an engine frame dropped by the 24 fps resampling carries to the next kept frame.
		pendingCut = pendingCut || smp.HistoryReset || cuts[smp.FrameID]
		if pick >= len(keep) || keep[pick] != i {
			continue
		}
		pick++
		doc.CameraTrack = append(doc.CameraTrack, takeCameraFrame{
			FrameID: smp.FrameID, TimestampUS: smp.TimestampUS - t0, PositionM: round9v3(smp.PositionM), RotationXYZW: round9v4(normalizeQuat(smp.RotationXYZW)),
			SensorWidthMM: smp.SensorWidthMM, SensorHeightMM: smp.SensorHeightMM, FocalLengthMM: smp.FocalLengthMM, SensorFit: "HORIZONTAL",
			HorizontalFOVRad: round9(HorizontalFOV(smp.SensorWidthMM, smp.FocalLengthMM)), ClipNearM: smp.ClipNearM, ClipFarM: smp.ClipFarM,
			HistoryReset: pendingCut,
		})
		pendingCut = false
	}
	doc.FrameCount = int64(len(doc.CameraTrack))
	// Lights: full state at start_frame, then every applied change inside the window.
	initial := map[string]lightPoint{}
	for _, l := range s.Control.Rig.Lights {
		initial[l.LightID] = lightPoint{frame: start, light: lightStateFromRig(l)}
	}
	sort.SliceStable(lights, func(i, j int) bool {
		if lights[i].frame != lights[j].frame {
			return lights[i].frame < lights[j].frame
		}
		return lights[i].seq < lights[j].seq
	})
	var inWindow []lightPoint
	for _, lp := range lights {
		if lp.frame <= start {
			initial[lp.light.LightID] = lightPoint{frame: start, seq: lp.seq, light: lp.light}
		} else if lp.frame <= end {
			inWindow = append(inWindow, lp)
		}
	}
	ids := make([]string, 0, len(initial))
	for id := range initial {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		doc.LightTrack = append(doc.LightTrack, toTakeLight(initial[id]))
	}
	for _, lp := range inWindow {
		doc.LightTrack = append(doc.LightTrack, toTakeLight(lp))
	}
	// Enhancer: effective state at start_frame and every applied change after.
	enhanced := false
	cur := enh[0]
	for _, p := range enh[1:] {
		if p.frame <= start {
			cur = p
		}
	}
	emit := func(p enhancerPoint, frame int64, reset bool) {
		active := p.active
		if active == "split" {
			// split_x is a monitoring aid; L2 always enhances the full frame.
			active = "on"
		}
		on := active == "on"
		enhanced = enhanced || on
		doc.EnhancerTrack = append(doc.EnhancerTrack, takeEnhancerEvent{FrameID: frame, Enabled: on, ActiveMode: active, Preset: StagePreset, Passes: p.spec.Passes,
			Intensity: p.spec.Intensity, LocalTone: p.spec.LocalTone, LocalStructure: p.spec.LocalStructure, HistoryReset: reset, AppliedRevision: p.revision, FallbackReason: p.fallback})
	}
	emit(cur, start, cuts[start] || (cur.frame == start && cur.reset))
	for _, p := range enh[1:] {
		if p.frame > start && p.frame <= end {
			emit(p, p.frame, p.reset || cuts[p.frame])
			cur = p
		}
	}
	for frame := range cuts {
		if frame > start && frame <= end {
			has := false
			for _, ev := range doc.EnhancerTrack {
				has = has || ev.FrameID == frame
			}
			if !has {
				emit(effectiveAt(enh, frame), frame, true)
			}
		}
	}
	sort.SliceStable(doc.EnhancerTrack, func(i, j int) bool { return doc.EnhancerTrack[i].FrameID < doc.EnhancerTrack[j].FrameID })
	switch look {
	case "":
		doc.LookReproducibility = LookRawCycles
		if enhanced {
			doc.LookReproducibility = LookCyclesPlusDLSS5
		}
	case LookCyclesPlusDLSS5:
		if !enhanced {
			return TakeLog{}, stageFieldErr(http.StatusUnprocessableEntity, "LOOK_NOT_REPRODUCIBLE", "look_reproducibility", "no enhancement was actually applied inside the take window")
		}
		doc.LookReproducibility = look
	default:
		doc.LookReproducibility = look
	}
	return doc, nil
}

func effectiveAt(enh []enhancerPoint, frame int64) enhancerPoint {
	cur := enh[0]
	for _, p := range enh[1:] {
		if p.frame <= frame {
			cur = p
		}
	}
	return cur
}

func toTakeLight(lp lightPoint) takeLightEvent {
	return takeLightEvent{FrameID: lp.frame, LightID: lp.light.LightID, Kind: lp.light.Kind, PositionM: round9v3(lp.light.PositionM), RotationXYZW: round9v4(normalizeQuat(lp.light.RotationXYZW)),
		Photometry: takeLightPhotometry{Unit: lp.light.Unit, Value: lp.light.Intensity}, Kelvin: lp.light.Kelvin, RGB: lp.light.TintRGB, Enabled: lp.light.Enabled, CommandSeq: lp.seq}
}

func round9(v float64) float64 {
	r := math.Round(v*1e9) / 1e9
	if r == 0 {
		return 0 // normalize -0
	}
	return r
}

func round9v3(v [3]float64) [3]float64 { return [3]float64{round9(v[0]), round9(v[1]), round9(v[2])} }
func round9v4(v [4]float64) [4]float64 {
	return [4]float64{round9(v[0]), round9(v[1]), round9(v[2]), round9(v[3])}
}

// VerifyTakeForReplay is used before any L2 GPU request: the take must belong
// to the caller's project, be sealed, and its Artifact bytes must still hash
// to the sealed sha256.
func (cp *StageControlPlane) VerifyTakeForReplay(ctx context.Context, auth Authority, projectID, takeID string) (StageTake, TakeLog, error) {
	if err := cp.authorize(ctx, auth, projectID, false); err != nil {
		return StageTake{}, TakeLog{}, err
	}
	t, err := cp.Store.GetTake(ctx, auth.OrganizationID, projectID, takeID)
	if err != nil {
		return StageTake{}, TakeLog{}, err
	}
	if t.State != "sealed" {
		return StageTake{}, TakeLog{}, stageErr(http.StatusConflict, "TAKE_NOT_SEALED", "take %s is %s", takeID, t.State)
	}
	if cp.Artifacts == nil {
		return StageTake{}, TakeLog{}, stageErr(http.StatusServiceUnavailable, "DEPENDENCY_UNAVAILABLE", "artifact service unavailable")
	}
	var buf bytes.Buffer
	ref := ContentRef{StoreID: t.ArtifactStoreID, ArtifactID: t.ArtifactID, VersionID: t.ArtifactVersionID}
	if _, err := cp.Artifacts.DownloadContent(ctx, auth, ref, "", "", &buf, t.SizeBytes); err != nil {
		if errors.Is(err, errInvalid) {
			return StageTake{}, TakeLog{}, stageErr(http.StatusConflict, "TAKE_HASH_MISMATCH", "take artifact content differs from the sealed take")
		}
		return StageTake{}, TakeLog{}, stageErr(http.StatusServiceUnavailable, "ARTIFACT_UNAVAILABLE", "take artifact unreadable")
	}
	if sha256Hex(buf.Bytes()) != t.SHA256 {
		return StageTake{}, TakeLog{}, stageErr(http.StatusConflict, "TAKE_HASH_MISMATCH", "take artifact content differs from the sealed sha256")
	}
	var doc TakeLog
	dec := json.NewDecoder(bytes.NewReader(buf.Bytes()))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil || doc.SchemaVersion != TakeLogSchemaVersion || doc.TakeID != t.TakeID || doc.ProjectID != projectID {
		return StageTake{}, TakeLog{}, stageErr(http.StatusConflict, "TAKE_INVALID", "take artifact is not a valid %s for this project", TakeLogSchemaVersion)
	}
	return t, doc, nil
}
