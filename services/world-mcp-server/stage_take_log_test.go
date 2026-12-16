package main

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func recordReq(key string) StageRecordTakeRequest {
	start, end := int64(100), int64(147)
	return StageRecordTakeRequest{Name: "Push-in with lamps", StartFrame: &start, EndFrame: &end, IdempotencyKey: key}
}

func TestStageTakeLogIsEngineNeutralDeterministicAndSealed(t *testing.T) {
	h := newStageHarness(t)
	s := h.streaming("k")
	ctx := context.Background()
	zero := int64(0)
	if _, err := h.cp.SetEnhancer(ctx, h.auth, h.project, s.SessionID, EnhancerSpec{Mode: "split", Passes: 2, Intensity: 0.85, LocalTone: 0.2, LocalStructure: 0.65, SplitX: 0.42}, &zero, ""); err != nil {
		t.Fatal(err)
	}
	on := true
	if _, err := h.cp.SequenceLights(ctx, h.auth, h.project, s.SessionID, []StageSequenceCue{{LightID: "lamp1", FrameOffset: 12, Patch: StageLightPatch{Enabled: &on}}}, []string{"top"}, 48, 24, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := h.cp.SetCamera(ctx, h.auth, h.project, s.SessionID, "cam_b", nil, "cut", ""); err != nil {
		t.Fatal(err)
	}
	h.runtime.push(StageRuntimeEvent{Type: "enhancer.fallback", Reason: "FRAME_TIMEOUT", FrameID: 130, FromMode: "split", WorkerGeneration: 1})
	if err := h.cp.Step(ctx, s.SessionID); err != nil {
		t.Fatal(err)
	}
	take, err := h.cp.RecordTake(ctx, h.auth, h.project, s.SessionID, recordReq("take-1"))
	if err != nil {
		t.Fatal(err)
	}
	if take.State != "sealed" || take.ArtifactID == "" || len(take.SHA256) != 64 || take.LookReproducibility != LookCyclesPlusDLSS5 {
		t.Fatalf("take not sealed: %+v", take)
	}
	raw := string(take.Payload)
	for _, forbidden := range []string{"split_x", "_cm", "Cm\"", "Location", "FRotator", "Actor", "/Game/", "Rotator", "SplitX"} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("take log leaks engine-private field %q", forbidden)
		}
	}
	var doc TakeLog
	if err := json.Unmarshal(take.Payload, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.SchemaVersion != "take-log/v1" || doc.FrameCount != 48 || len(doc.CameraTrack) != 48 || doc.CoordinateSystem.Up != "+Y" || doc.CoordinateSystem.Handedness != "right" || doc.CoordinateSystem.Unit != "meter" {
		t.Fatalf("header %+v", doc)
	}
	cf := doc.CameraTrack[0]
	if cf.SensorFit != "HORIZONTAL" || math.Abs(cf.HorizontalFOVRad-2*math.Atan(36.0/70.0)) > 1e-9 {
		t.Fatal("optics wrong", cf)
	}
	if doc.Color.ManualEV100 != 9.5 || doc.Color.ViewTransform != "AgX_Base_sRGB" {
		t.Fatal("color pipeline lost", doc.Color)
	}
	units := map[string]string{}
	for _, l := range doc.LightTrack {
		units[l.LightID] = l.Photometry.Unit
	}
	if units["sun"] != "lux" || units["top"] != "cd" || units["lamp1"] != "lm" {
		t.Fatal("photometric units", units)
	}
	// Enhancer track records what actually applied: split -> full-frame on,
	// then the fallback at frame 130 turns it off with the reason.
	var sawOn, sawFallback bool
	for _, e := range doc.EnhancerTrack {
		if e.Enabled && e.ActiveMode == "on" && e.Passes == 2 {
			sawOn = true
		}
		if e.FrameID == 130 && !e.Enabled && e.FallbackReason == "FRAME_TIMEOUT" {
			sawFallback = true
		}
	}
	if !sawOn || !sawFallback {
		t.Fatalf("enhancer track does not reflect applied state: %+v", doc.EnhancerTrack)
	}
	// Deterministic: canonical bytes hash to the sealed sha256 and the
	// artifact readback matches.
	canon, _ := canonicalTakeBytes(doc)
	if sha256Hex(canon) != take.SHA256 {
		t.Fatal("take hash is not deterministic over canonical JSON")
	}
	// Idempotent replay returns the same take without a second upload.
	again, err := h.cp.RecordTake(ctx, h.auth, h.project, s.SessionID, recordReq("take-1"))
	if err != nil || again.TakeID != take.TakeID || h.arts.uploads != 1 {
		t.Fatal("replay produced a second authoritative take", err, h.arts.uploads)
	}
	other := recordReq("take-1")
	other.Name = "different"
	if _, err := h.cp.RecordTake(ctx, h.auth, h.project, s.SessionID, other); errCode(err) != "IDEMPOTENCY_CONFLICT" {
		t.Fatal("same key different take accepted:", err)
	}
	if _, _, err := h.cp.VerifyTakeForReplay(ctx, h.auth, h.project, take.TakeID); err != nil {
		t.Fatal("sealed take failed replay verification:", err)
	}
	if _, _, err := h.cp.VerifyTakeForReplay(ctx, Authority{UserID: "x", OrganizationID: "org-z"}, h.project, take.TakeID); errCode(err) != "NOT_FOUND" {
		t.Fatal("cross-project take visible:", err)
	}
	// Replacing the Artifact content after sealing is caught before any GPU request.
	h.arts.mu.Lock()
	h.arts.content[take.ArtifactVersionID] = []byte(strings.Replace(raw, "Push-in", "Push-ix", 1))
	h.arts.mu.Unlock()
	if _, _, err := h.cp.VerifyTakeForReplay(ctx, h.auth, h.project, take.TakeID); errCode(err) != "TAKE_HASH_MISMATCH" {
		t.Fatal("replaced artifact accepted for replay:", err)
	}
}

func TestStageTakeResumesAfterLostUploadResponse(t *testing.T) {
	h := newStageHarness(t)
	s := h.streaming("k")
	h.arts.failNext = 1
	if _, err := h.cp.RecordTake(context.Background(), h.auth, h.project, s.SessionID, recordReq("t")); errCode(err) != "ARTIFACT_UNAVAILABLE" {
		t.Fatal(err)
	}
	pending, err := h.store.GetTakeByKey(context.Background(), h.org, h.project, s.SessionID, "t")
	if err != nil || pending.State != "sealing" {
		t.Fatal("unsealed take must stay sealing", pending.State, err)
	}
	if _, _, err := h.cp.VerifyTakeForReplay(context.Background(), h.auth, h.project, pending.TakeID); errCode(err) != "TAKE_NOT_SEALED" {
		t.Fatal("unsealed take replayable:", err)
	}
	sealed, err := h.cp.RecordTake(context.Background(), h.auth, h.project, s.SessionID, recordReq("t"))
	if err != nil || sealed.State != "sealed" || sealed.TakeID != pending.TakeID || h.arts.uploads != 1 {
		t.Fatal("resume did not reuse the same write_id/take", err, h.arts.uploads)
	}
}

func TestStageTakeRejectsTamperedArtifactAndUnreproducibleLook(t *testing.T) {
	h := newStageHarness(t)
	s := h.streaming("k")
	req := recordReq("plus")
	req.LookReproducibility = LookCyclesPlusDLSS5
	if _, err := h.cp.RecordTake(context.Background(), h.auth, h.project, s.SessionID, req); errCode(err) != "LOOK_NOT_REPRODUCIBLE" {
		t.Fatal("plus look accepted without applied enhancement:", err)
	}
	raw, err := h.cp.RecordTake(context.Background(), h.auth, h.project, s.SessionID, recordReq("raw"))
	if err != nil || raw.LookReproducibility != LookRawCycles {
		t.Fatal("raw take", raw.LookReproducibility, err)
	}
	h.arts.tamper = true
	if _, err := h.cp.RecordTake(context.Background(), h.auth, h.project, s.SessionID, recordReq("tampered")); errCode(err) != "ARTIFACT_HASH_MISMATCH" {
		t.Fatal("tampered readback sealed:", err)
	}
	h.runtime.samplesErr = nil
	short := recordReq("short")
	end := int64(10_000_000)
	short.EndFrame = &end
	if _, err := h.cp.RecordTake(context.Background(), h.auth, h.project, s.SessionID, short); errCode(err) != "INVALID_TAKE_WINDOW" {
		t.Fatal("oversized window accepted:", err)
	}
}

func TestStageTakeRequiresStreaming(t *testing.T) {
	h := newStageHarness(t)
	s := h.open("k")
	if _, err := h.cp.RecordTake(context.Background(), h.auth, h.project, s.SessionID, recordReq("t")); errCode(err) != "STAGE_NOT_STREAMING" {
		t.Fatal(err)
	}
}

func TestTakeSampleIndicesResampleEngineRateTo24FPS(t *testing.T) {
	// 60 Hz engine frames over 2 s resample to the 24 fps grid with real (nearest) frames.
	var samples []StageCameraSample
	for f := int64(0); f < 121; f++ {
		samples = append(samples, StageCameraSample{FrameID: 1000 + f, TimestampUS: f * 16_667})
	}
	idx := takeSampleIndices(samples)
	if len(idx) != 49 {
		t.Fatalf("want 49 frames at 24 fps over 2 s, got %d", len(idx))
	}
	for k, i := range idx {
		target := float64(k) * 1e6 / 24
		if d := math.Abs(float64(samples[i].TimestampUS) - target); d > 8_334 {
			t.Fatalf("frame %d picked %d us away from the grid", k, int64(d))
		}
		if k > 0 && i <= idx[k-1] {
			t.Fatalf("indices must strictly increase: %v", idx)
		}
	}
	// Already at 24 fps: keep everything.
	var slow []StageCameraSample
	for f := int64(0); f < 10; f++ {
		slow = append(slow, StageCameraSample{FrameID: f, TimestampUS: f * 41_667})
	}
	if got := takeSampleIndices(slow); len(got) != 10 {
		t.Fatalf("24 fps input must be kept whole, got %d", len(got))
	}
}

// A21: a light cue is recorded on the frame where the runtime saw it show up, not on the
// nominal applied frame + offset (Remote Control lands one call per engine tick).
func TestTakeLightCuesUseTheFrameTheRuntimeSawThemShowUp(t *testing.T) {
	h := newStageHarness(t)
	s := h.streaming("k")
	ctx := context.Background()
	on := true
	if _, err := h.cp.SequenceLights(ctx, h.auth, h.project, s.SessionID, []StageSequenceCue{{LightID: "lamp1", FrameOffset: 12, Patch: StageLightPatch{Enabled: &on}}}, nil, 48, 24, ""); err != nil {
		t.Fatal(err)
	}
	lampOn := func(key string) (int64, int64) {
		take, err := h.cp.RecordTake(ctx, h.auth, h.project, s.SessionID, recordReq(key))
		if err != nil {
			t.Fatal(err)
		}
		var doc TakeLog
		if err := json.Unmarshal(take.Payload, &doc); err != nil {
			t.Fatal(err)
		}
		for _, l := range doc.LightTrack {
			if l.LightID == "lamp1" && l.Enabled && l.FrameID > doc.StartFrame {
				return l.FrameID, l.CommandSeq
			}
		}
		t.Fatalf("lamp1 cue missing: %+v", doc.LightTrack)
		return 0, 0
	}
	nominal, seq := lampOn("take-nominal")
	h.runtime.mu.Lock()
	h.runtime.shown = map[int64][]StageLightApplied{nominal + 7: {{CommandSeq: seq, LightID: "lamp1"}}}
	h.runtime.mu.Unlock()
	if got, _ := lampOn("take-measured"); got != nominal+7 {
		t.Fatalf("lamp1 recorded at %d, runtime saw it at %d", got, nominal+7)
	}
}
