package main

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func rotate(q [4]float64, v [3]float64) [3]float64 { return mulMatVec(quatToMat(q), v) }

func TestStageAxisContractPreservesForwardRightUp(t *testing.T) {
	// glTF forward (-Z), right (+X), up (+Y) map to UE +X, +Y, +Z.
	for _, tc := range []struct{ g, ue [3]float64 }{
		{[3]float64{0, 0, -1}, [3]float64{100, 0, 0}},
		{[3]float64{1, 0, 0}, [3]float64{0, 100, 0}},
		{[3]float64{0, 1, 0}, [3]float64{0, 0, 100}},
	} {
		got := GLTFToUEPosition(tc.g)
		for i := range got {
			if !near(got[i], tc.ue[i]) {
				t.Fatalf("%v -> %v, want %v", tc.g, got, tc.ue)
			}
		}
		back := UEToGLTFPosition(got)
		for i := range back {
			if !near(back[i], tc.g[i]) {
				t.Fatal("position round trip", back)
			}
		}
	}
}

func TestStageRotationConjugationIsConsistent(t *testing.T) {
	for _, q := range [][4]float64{
		{0, 0, 0, 1}, directionQuat(30, -15), directionQuat(-120, 40), normalizeQuat([4]float64{0.3, -0.2, 0.5, 0.8}),
	} {
		que := GLTFToUERotation(q)
		for _, v := range [][3]float64{{1, 0, 0}, {0, 1, 0}, {0, 0, -1}, {0.3, -0.4, 0.5}} {
			// R_ue(M v) == M R_g(v)
			lhs := rotate(que, mulMatVec(stageAxis, v))
			rhs := mulMatVec(stageAxis, rotate(q, v))
			for i := range lhs {
				if math.Abs(lhs[i]-rhs[i]) > 1e-9 {
					t.Fatalf("conjugation mismatch q=%v v=%v %v %v", q, v, lhs, rhs)
				}
			}
		}
		back := UEToGLTFRotation(que)
		dot := math.Abs(back[0]*q[0] + back[1]*q[1] + back[2]*q[2] + back[3]*q[3])
		if !near(dot, 1) {
			t.Fatal("rotation round trip", q, back)
		}
		// A glTF camera's -Z forward lands on the UE actor's +X forward.
		fwdG := mulMatVec(stageAxis, rotate(q, [3]float64{0, 0, -1}))
		fwdUE := rotate(que, [3]float64{1, 0, 0})
		for i := range fwdG {
			if math.Abs(fwdG[i]-fwdUE[i]) > 1e-9 {
				t.Fatal("camera forward convention broken")
			}
		}
	}
}

func TestStageDirectionQuatPointsAtAzimuthElevation(t *testing.T) {
	f := rotate(directionQuat(90, 0), [3]float64{0, 0, -1})
	if !near(f[0], 1) || !near(f[1], 0) || !near(f[2], 0) {
		t.Fatal("azimuth 90 should face +X", f)
	}
	f = rotate(directionQuat(0, -90), [3]float64{0, 0, -1})
	if !near(f[1], -1) {
		t.Fatal("elevation -90 should face down", f)
	}
}

func TestStageRCAdapterWireFormatAndReceipt(t *testing.T) {
	var got map[string]any
	rc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/remote/object/call" {
			http.Error(w, "bad route", 404)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		inner := map[string]any{}
		_ = json.Unmarshal([]byte(got["parameters"].(map[string]any)["PayloadJson"].(string)), &inner)
		got["inner"] = inner
		ret, _ := json.Marshal(StageAppliedReceipt{AppliedFrameID: 4242, CommandSeq: 7, SessionGeneration: 3})
		_ = json.NewEncoder(w).Encode(map[string]string{"ReturnValue": string(ret)})
	}))
	defer rc.Close()
	sup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/v1/stage/camera-samples":
			_ = json.NewEncoder(w).Encode(map[string]any{"samples": []map[string]any{{"frame_id": 1, "timestamp_us": 10, "location_cm": []float64{100, 0, 160}, "rotation_quat_xyzw": []float64{0, 0, 0, 1}, "sensor_width_mm": 36, "sensor_height_mm": 20.25, "focal_length_mm": 35, "clip_near_cm": 10, "clip_far_cm": 100000}},
				"light_applied": []map[string]any{{"command_seq": 5, "light_id": "lamp1", "frame_id": 1}, {"command_seq": 5, "light_id": "lamp2", "frame_id": 9}}})
		case "/internal/v1/stage/identity":
			_ = json.NewEncoder(w).Encode(map[string]any{"protocol_version": StageRuntimeProtocol, "ready": true, "gpu_uuids": []string{"GPU-1"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer sup.Close()
	rt, err := NewHTTPStageRuntime(sup.URL, rc.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	light := StageLightState{LightID: "top", Kind: "point", PositionM: [3]float64{1, 3, -2}, RotationXYZW: [4]float64{0, 0, 0, 1}, Unit: "cd", Intensity: 800, Kelvin: 3200, TintRGB: [3]float64{1, 0.9, 0.8}, Enabled: true}
	receipt, err := rt.Apply(context.Background(), StageRuntimeCommand{SessionGeneration: 3, CommandSeq: 7, Kind: "control_light", Lights: []StageLightCue{{Light: light}}})
	if err != nil || receipt.AppliedFrameID != 4242 {
		t.Fatal(receipt, err)
	}
	if got["objectPath"] != DefaultStageRCObjectPath || got["functionName"] != "ApplyStageCommand" {
		t.Fatal("rc envelope", got)
	}
	inner := got["inner"].(map[string]any)
	ue := inner["Lights"].([]any)[0].(map[string]any)
	loc := ue["LocationCm"].([]any)
	if inner["AxisContract"] != StageAxisContract || !near(loc[0].(float64), 200) || !near(loc[1].(float64), 100) || !near(loc[2].(float64), 300) || ue["IntensityUnits"] != "Candelas" {
		t.Fatalf("UE conversion wrong: %+v", ue)
	}
	samples, err := rt.CameraSamples(context.Background(), 3, 1, 1)
	if err != nil || len(samples) != 1 {
		t.Fatal(samples, err)
	}
	if p := samples[0].PositionM; !near(p[0], 0) || !near(p[1], 1.6) || !near(p[2], -1) || !near(samples[0].ClipFarM, 1000) {
		t.Fatal("sample not converted back to metres", samples[0])
	}
	if la := samples[0].LightsApplied; len(la) != 1 || la[0].LightID != "lamp1" || la[0].CommandSeq != 5 {
		t.Fatal("light cue seen on frame 1 not attached to its sample", la)
	}
	raw, _ := json.Marshal(samples)
	if strings.Contains(string(raw), "cm") {
		t.Fatal("UE units leaked from adapter")
	}
	id, err := rt.Identity(context.Background())
	if err != nil || !id.Ready || id.ProtocolVersion != StageRuntimeProtocol {
		t.Fatal(id, err)
	}
}
