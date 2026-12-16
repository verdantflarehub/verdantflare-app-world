package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/verdantflarehub/verdantflare-app-world/internal/world"
)

type signalingRuntime struct {
	*fakeRuntime
	smu    sync.Mutex
	calls  []StageSignalRequest
	answer string
}

func (r *signalingRuntime) Signal(_ context.Context, action string, req StageSignalRequest) (StageSignalAnswer, error) {
	r.smu.Lock()
	defer r.smu.Unlock()
	r.calls = append(r.calls, req)
	return StageSignalAnswer{SDPAnswer: r.answer, PCGeneration: 1, ICECandidates: []stageICECandidateV{
		{Candidate: "candidate:1 1 udp 2122260223 203.0.113.7 50000 typ host", SDPMid: "0"},
		{Candidate: "candidate:2 1 tcp 1 pod.world.svc.cluster.local 30010 typ host", SDPMid: "0"},
	}}, nil
}

type fakeReplay struct {
	available bool
	plans     []StageReplayPlan
}

func (f *fakeReplay) EnhancerAvailable(context.Context) (bool, string) {
	if f.available {
		return true, ""
	}
	return false, "test"
}

func (f *fakeReplay) Submit(_ context.Context, plan StageReplayPlan) (StageReplayReceipt, error) {
	f.plans = append(f.plans, plan)
	return StageReplayReceipt{ReplayJobID: plan.ReplayJobID, Status: "queued"}, nil
}

type stageHTTPFixture struct {
	h       *stageHarness
	srv     *Server
	api     http.Handler
	mcp     http.Handler
	token   string
	rt      *signalingRuntime
	replay  *fakeReplay
	org     string
	user    string
	session string
}

func newStageHTTPFixture(t *testing.T) *stageHTTPFixture {
	t.Helper()
	h := newStageHarness(t)
	org, user := uuid.NewString(), uuid.NewString()
	h.org = org
	h.projects.grant(org, h.project, true)
	h.auth = Authority{UserID: user, OrganizationID: org, RequestID: uuid.NewString()}
	rt := &signalingRuntime{fakeRuntime: h.runtime, answer: "v=0\r\no=vf-frame-bus 1 1 IN IP4 0.0.0.0\r\ns=VFStage\r\n"}
	h.cp.Runtime = rt
	replay := &fakeReplay{available: true}
	tok := strings.Repeat("s", 40)
	srv, err := NewServer(ServerConfig{Store: NewMemoryJobStore(), Projects: h.projects, Artifacts: h.arts, ServiceToken: tok, Stage: h.cp, StageReplay: replay})
	if err != nil {
		t.Fatal(err)
	}
	biz, err := srv.BusinessHandler(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &stageHTTPFixture{h: h, srv: srv, api: biz, mcp: srv.MCPHandler(), token: tok, rt: rt, replay: replay, org: org, user: user}
}

func (f *stageHTTPFixture) post(t *testing.T, path, user string, body any, hdr map[string]string) (int, map[string]any, http.Header) {
	t.Helper()
	raw, _ := json.Marshal(body)
	if s, ok := body.(string); ok {
		raw = []byte(s)
	}
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(raw)))
	req.Header.Set("Authorization", "Bearer "+f.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Organization-Id", f.org)
	req.Header.Set("X-User-Id", user)
	req.Header.Set("X-Request-Id", uuid.NewString())
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.api.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if strings.Contains(rec.Body.String(), ":30010") || strings.Contains(rec.Body.String(), "svc.cluster.local") {
		t.Fatalf("%s leaked an internal endpoint: %s", path, rec.Body.String())
	}
	return rec.Code, out, rec.Header()
}

func errorCode(out map[string]any) string {
	if e, ok := out["error"].(map[string]any); ok {
		c, _ := e["code"].(string)
		return c
	}
	return ""
}

// streamingSession opens through HTTP and drives the reconciler to streaming.
func (f *stageHTTPFixture) streamingSession(t *testing.T) string {
	t.Helper()
	status, out, hdr := f.post(t, "/internal/v1/world/stage/open", f.user, map[string]any{
		"project_id": f.h.project, "set_revision_id": f.h.rev, "asset_id": "a", "set_id": "s",
		"initial_enhancer": map[string]any{"mode": "off", "preset": "honest_tench", "passes": 1, "intensity": 1, "local_tone": 0, "local_structure": 0, "split_x": 0.5, "transport": "e1"},
	}, map[string]string{"Idempotency-Key": "open-1"})
	if status != http.StatusOK || hdr.Get(world.StageProtocolHeader) != world.StageProtocolValue {
		t.Fatalf("open: %d %v", status, out)
	}
	sid := out["stage_session_id"].(string)
	f.h.stepUntil(sid, 10, stateIs(StageStreaming))
	f.session = sid
	return sid
}

func TestStageHTTPOpenStatusCapabilitiesTelemetryAndSeats(t *testing.T) {
	f := newStageHTTPFixture(t)
	sid := f.streamingSession(t)

	status, out, _ := f.post(t, "/api/v1/world/stage/status", f.user, map[string]any{"stage_session_id": sid}, nil)
	if status != http.StatusOK || out["state"] != StageStreaming || out["seat_role"] != "director" || out["seat_generation"].(float64) != 1 {
		t.Fatalf("status: %d %v", status, out)
	}
	caps := out["capabilities"].(map[string]any)["enhancer"].(map[string]any)
	if caps["available"] != true || caps["e2_status"] != "reserved_pending_wine_upgrade" {
		t.Fatalf("capabilities: %v", caps)
	}
	if got, _ := json.Marshal(caps["supported_transports"]); string(got) != `["e0","e1"]` {
		t.Fatalf("supported_transports must be honest e0/e1, got %s", got)
	}
	tel := out["telemetry"].(map[string]any)
	for _, k := range []string{"ue_render_ms", "dlss5_ms", "bus_compose_ms", "nvenc_ms", "fps", "frame_id"} {
		if _, ok := tel[k]; !ok {
			t.Fatalf("telemetry missing %s: %v", k, tel)
		}
	}
	for _, forbidden := range []string{"max_session", "expires", "session_deadline", "hard_limit"} {
		for k := range out {
			if strings.Contains(k, forbidden) {
				t.Fatalf("A03 forbids session hard caps / expiry fields, got %s", k)
			}
		}
	}
	if out["idle_timeout_sec"].(float64) != 300 {
		t.Fatalf("idle timeout must default to 300: %v", out["idle_timeout_sec"])
	}
	sig := out["signaling"].(map[string]any)
	if sig["session"] != "/api/v1/world/stage/webrtc/session" || sig["datachannel_label"] != "vf-stage-control" {
		t.Fatalf("signaling must be relative facade paths: %v", sig)
	}

	// Observer: same organization and project, different user.
	observer := uuid.NewString()
	_, obs, _ := f.post(t, "/api/v1/world/stage/status", observer, map[string]any{"stage_session_id": sid}, nil)
	if obs["seat_role"] != "observer" {
		t.Fatalf("observer seat: %v", obs)
	}

	// Replaying open with the same key returns the same session.
	status, again, _ := f.post(t, "/internal/v1/world/stage/open", f.user, map[string]any{
		"project_id": f.h.project, "set_revision_id": f.h.rev, "idempotency_key": "open-1", "asset_id": "a", "set_id": "s",
		"initial_enhancer": map[string]any{"mode": "off", "preset": "honest_tench", "passes": 1, "intensity": 1, "local_tone": 0, "local_structure": 0, "split_x": 0.5, "transport": "e1"},
	}, nil)
	if status != http.StatusOK || again["stage_session_id"] != sid || again["replayed"] != true {
		t.Fatalf("open replay: %d %v", status, again)
	}

	// Cross-organization callers cannot see the session.
	other := *f
	other.org = uuid.NewString()
	if status, out, _ := other.post(t, "/api/v1/world/stage/status", f.user, map[string]any{"stage_session_id": sid}, nil); status != http.StatusNotFound {
		t.Fatalf("cross-org status visible: %d %v", status, out)
	}
}

func TestStageHTTPIdempotencyIdentityAndBounds(t *testing.T) {
	f := newStageHTTPFixture(t)
	sid := f.streamingSession(t)
	if status, out, _ := f.post(t, "/internal/v1/world/stage/close", f.user, map[string]any{"stage_session_id": sid, "idempotency_key": "a"}, map[string]string{"Idempotency-Key": "b"}); status != http.StatusBadRequest || errorCode(out) != "IDEMPOTENCY_KEY_MISMATCH" {
		t.Fatalf("header/body mismatch: %d %v", status, out)
	}
	for _, key := range stageForbiddenKeys {
		if status, out, _ := f.post(t, "/internal/v1/world/stage/status", f.user, map[string]any{"stage_session_id": sid, key: "x"}, nil); status != http.StatusBadRequest || errorCode(out) != "FORBIDDEN_CLIENT_IDENTITY" {
			t.Fatalf("%s accepted: %d %v", key, status, out)
		}
	}
	big := map[string]any{"stage_session_id": sid, "offer_sdp": "v=0" + strings.Repeat("a", world.StageSignalingMaxBody)}
	if status, out, _ := f.post(t, "/internal/v1/world/stage/webrtc/session", f.user, big, nil); status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized signaling: %d %v", status, out)
	}
	if status, _, _ := f.post(t, "/internal/v1/world/stage/status", f.user, map[string]any{"stage_session_id": sid, "bogus": 1}, nil); status != http.StatusBadRequest {
		t.Fatalf("unknown field accepted: %d", status)
	}
	for _, path := range []string{"/internal/v1/world/stage/enhancer.set", "/internal/v1/world/stage/split_x", "/internal/v1/world/stage/"} {
		if status, _, hdr := f.post(t, path, f.user, map[string]any{}, nil); status != http.StatusNotFound || hdr.Get(world.StageProtocolHeader) != world.StageProtocolValue {
			t.Fatalf("%s: %d", path, status)
		}
	}
	// Without a control plane every route fails closed.
	srv, _ := NewServer(ServerConfig{Store: NewMemoryJobStore(), Projects: f.h.projects, Artifacts: f.h.arts, ServiceToken: f.token})
	biz, _ := srv.BusinessHandler(nil)
	bare := *f
	bare.api = biz
	for _, action := range world.StageHTTPActions {
		if status, out, _ := bare.post(t, "/internal/v1/world/stage/"+action, f.user, map[string]any{}, nil); status != http.StatusServiceUnavailable || errorCode(out) != "STAGE_BACKEND_UNAVAILABLE" {
			t.Fatalf("%s without stage: %d %v", action, status, out)
		}
	}
}

func TestStageHTTPDashboardControlShapes(t *testing.T) {
	f := newStageHTTPFixture(t)
	sid := f.streamingSession(t)
	// Flat dashboard light fields with intensity_cd on a cd light.
	if status, out, _ := f.post(t, "/api/v1/world/stage/control_light", f.user, map[string]any{
		"stage_session_id": sid, "idempotency_key": "l1", "command_seq": 1, "light_id": "top", "kelvin": 3200.0, "manual_ev100": 9.5, "locked_transform": true,
	}, nil); status != http.StatusOK || out["status"] != "applied" {
		t.Fatalf("control_light: %d %v", status, out)
	}
	if status, out, _ := f.post(t, "/api/v1/world/stage/control_light", f.user, map[string]any{
		"stage_session_id": sid, "light_id": "top", "kelvin": 3200.0, "manual_ev100": 12.0,
	}, nil); status != http.StatusUnprocessableEntity || errorCode(out) != "MANUAL_EV100_FIXED" {
		t.Fatalf("manual_ev100 drift accepted: %d %v", status, out)
	}
	if status, out, _ := f.post(t, "/api/v1/world/stage/control_light", f.user, map[string]any{
		"stage_session_id": sid, "light_id": "lamp1", "intensity_cd": 30.0,
	}, nil); status != http.StatusUnprocessableEntity || errorCode(out) != "INTENSITY_UNIT_MISMATCH" {
		t.Fatalf("intensity_cd on lm light accepted: %d %v", status, out)
	}
	// Dashboard sequence steps with lock_top_light.
	if status, out, _ := f.post(t, "/api/v1/world/stage/sequence_lights", f.user, map[string]any{
		"stage_session_id": sid, "idempotency_key": "seq1", "lock_top_light": true,
		"steps": []map[string]any{{"light_id": "lamp1", "start_frame": 12, "end_frame": 23, "kelvin": 2850.0}},
	}, nil); status != http.StatusOK {
		t.Fatalf("sequence steps: %d %v", status, out)
	}
	last := f.rt.applied[len(f.rt.applied)-1]
	if !containsString(last.LockLights, "top") || containsString(last.LockLights, "lamp1") || last.DurationFrames != 24 {
		t.Fatalf("lock_top_light not honoured: %+v", last)
	}
	// set_camera: history_reset implies cut.
	if status, out, _ := f.post(t, "/api/v1/world/stage/set_camera", f.user, map[string]any{"stage_session_id": sid, "camera_id": "cam_b", "history_reset": true}, nil); status != http.StatusOK || out["history_reset"] != true {
		t.Fatalf("set_camera: %d %v", status, out)
	}
	if status, _, _ := f.post(t, "/api/v1/world/stage/set_camera", f.user, map[string]any{"stage_session_id": sid, "camera_id": "cam_b", "transition": "spline", "history_reset": true}, nil); status != http.StatusUnprocessableEntity {
		t.Fatalf("spline with history_reset accepted: %d", status)
	}
	// Enhancer optimistic lock via HTTP.
	spec := map[string]any{"mode": "on", "passes": 2, "intensity": 0.8, "local_tone": 0.2, "local_structure": 0.6, "split_x": 0.5}
	status, out, _ := f.post(t, "/api/v1/world/stage/enhancer/set", f.user, map[string]any{"stage_session_id": sid, "spec": spec, "expected_revision": 0}, nil)
	if status != http.StatusOK || out["enhancer"].(map[string]any)["revision"].(float64) < 1 {
		t.Fatalf("enhancer/set: %d %v", status, out)
	}
	if status, out, _ := f.post(t, "/api/v1/world/stage/enhancer/set", f.user, map[string]any{"stage_session_id": sid, "spec": spec, "expected_revision": 0}, nil); status != http.StatusConflict {
		t.Fatalf("stale expected_revision accepted: %d %v", status, out)
	}
	e2 := map[string]any{"mode": "on", "passes": 1, "intensity": 1, "local_tone": 0, "local_structure": 0, "split_x": 0.5, "transport": "e2"}
	if status, out, _ := f.post(t, "/api/v1/world/stage/enhancer/set", f.user, map[string]any{"stage_session_id": sid, "spec": e2, "expected_revision": 1}, nil); status != http.StatusUnprocessableEntity || errorCode(out) != "ENHANCER_TRANSPORT_UNSUPPORTED" {
		t.Fatalf("e2 accepted: %d %v", status, out)
	}
}

func TestStageHTTPWebRTCSignalingSeatsAndLeakGuard(t *testing.T) {
	f := newStageHTTPFixture(t)
	sid := f.streamingSession(t)
	status, out, _ := f.post(t, "/api/v1/world/stage/webrtc/session", f.user, map[string]any{"stage_session_id": sid, "offer_sdp": "v=0\r\ns=offer\r\n"}, nil)
	if status != http.StatusOK || out["seat_role"] != "director" || out["answer_sdp"] == "" || out["datachannel_label"] != "vf-stage-control" {
		t.Fatalf("webrtc/session: %d %v", status, out)
	}
	if cands := out["ice_candidates"].([]any); len(cands) != 1 {
		t.Fatalf("internal candidate not filtered: %v", cands)
	}
	wid := out["webrtc_session_id"].(string)
	observer := uuid.NewString()
	_, obs, _ := f.post(t, "/api/v1/world/stage/webrtc/session", observer, map[string]any{"stage_session_id": sid, "offer_sdp": "v=0\r\n"}, nil)
	if obs["seat_role"] != "observer" || obs["webrtc_session_id"] == wid {
		t.Fatalf("observer signaling: %v", obs)
	}
	if f.rt.calls[len(f.rt.calls)-1].SeatRole != "observer" {
		t.Fatal("observer seat not forwarded to frame bus")
	}
	// Observers cannot drive the stage.
	for path, body := range map[string]map[string]any{
		"/api/v1/world/stage/enhancer/set":  {"stage_session_id": sid, "spec": map[string]any{"mode": "off", "passes": 1, "intensity": 1, "local_tone": 0, "local_structure": 0, "split_x": 0.5}},
		"/api/v1/world/stage/control_light": {"stage_session_id": sid, "light_id": "top", "kelvin": 3000.0},
		"/api/v1/world/stage/set_camera":    {"stage_session_id": sid, "camera_id": "cam_b"},
		"/api/v1/world/stage/record_take":   {"stage_session_id": sid, "idempotency_key": "obs-take"},
	} {
		if status, out, _ := f.post(t, path, observer, body, nil); status != http.StatusForbidden || errorCode(out) != "DIRECTOR_SEAT_REQUIRED" {
			t.Fatalf("observer drove %s: %d %v", path, status, out)
		}
	}
	if status, out, _ := f.post(t, "/api/v1/world/stage/webrtc/ice", f.user, map[string]any{"stage_session_id": sid, "webrtc_session_id": "wrtc_forged", "candidate": map[string]any{"candidate": "candidate:1 1 udp 1 198.51.100.1 1 typ host", "sdp_mid": "0", "sdp_mline_index": 0}}, nil); status != http.StatusNotFound {
		t.Fatalf("forged webrtc_session_id accepted: %d %v", status, out)
	}
	if status, out, _ := f.post(t, "/api/v1/world/stage/webrtc/ice", f.user, map[string]any{"stage_session_id": sid, "webrtc_session_id": wid, "candidate": map[string]any{"candidate": "candidate:1 1 udp 1 198.51.100.1 1 typ host", "sdp_mid": "0", "sdp_mline_index": 0}}, nil); status != http.StatusOK || out["accepted"] != true {
		t.Fatalf("ice: %d %v", status, out)
	}
	if status, _, _ := f.post(t, "/api/v1/world/stage/webrtc/ice", f.user, map[string]any{"stage_session_id": sid, "webrtc_session_id": wid, "candidate": map[string]any{"candidate": "a=evil\r\n"}}, nil); status != http.StatusUnprocessableEntity {
		t.Fatalf("malformed ice accepted: %d", status)
	}
	f.rt.answer = "v=0\r\nc=IN IP4 pod:30010\r\n"
	if status, out, _ := f.post(t, "/api/v1/world/stage/webrtc/session", f.user, map[string]any{"stage_session_id": sid, "offer_sdp": "v=0\r\n"}, nil); status != http.StatusBadGateway || errorCode(out) != "UNSAFE_UPSTREAM_ENDPOINT" {
		t.Fatalf("leaking answer relayed: %d %v", status, out)
	}
	if status, out, _ := f.post(t, "/api/v1/world/stage/webrtc/close", f.user, map[string]any{"stage_session_id": sid, "webrtc_session_id": wid}, nil); status != http.StatusOK || out["closed"] != true {
		t.Fatalf("webrtc/close: %d %v", status, out)
	}
	// Manual close fences the session; signaling and control then refuse.
	if status, out, _ := f.post(t, "/api/v1/world/stage/close", f.user, map[string]any{"stage_session_id": sid, "idempotency_key": "c1", "reason": "manual_user_close"}, nil); status != http.StatusOK || out["state"] != StageSealing {
		t.Fatalf("close: %d %v", status, out)
	}
	if status, out, _ := f.post(t, "/api/v1/world/stage/control_light", f.user, map[string]any{"stage_session_id": sid, "light_id": "top", "kelvin": 3000.0}, nil); status != http.StatusConflict || errorCode(out) != "STAGE_SESSION_CLOSING" {
		t.Fatalf("control after close: %d %v", status, out)
	}
	if status, out, _ := f.post(t, "/api/v1/world/stage/webrtc/close", f.user, map[string]any{"stage_session_id": sid, "webrtc_session_id": wid}, nil); status != http.StatusOK || out["closed"] != true {
		t.Fatalf("webrtc/close after seal: %d %v", status, out)
	}
}

func TestStageHTTPRecordTakeAndReplayRender(t *testing.T) {
	f := newStageHTTPFixture(t)
	sid := f.streamingSession(t)
	spec := map[string]any{"mode": "split", "passes": 2, "intensity": 0.85, "local_tone": 0.2, "local_structure": 0.65, "split_x": 0.42}
	if status, out, _ := f.post(t, "/api/v1/world/stage/enhancer/set", f.user, map[string]any{"stage_session_id": sid, "spec": spec, "expected_revision": 0}, nil); status != http.StatusOK {
		t.Fatalf("enhancer: %d %v", status, out)
	}
	f.rt.mu.Lock()
	f.rt.frame = 200
	f.rt.mu.Unlock()
	take := map[string]any{"stage_session_id": sid, "idempotency_key": "take-1", "fps": 24, "frame_count": 48, "look_reproducibility": "l2_cycles_plus_dlss5"}
	status, out, _ := f.post(t, "/api/v1/world/stage/record_take", f.user, take, nil)
	if status != http.StatusOK || out["state"] != "sealed" || len(out["take_sha256"].(string)) != 64 || out["frame_count"].(float64) != 48 {
		t.Fatalf("record_take: %d %v", status, out)
	}
	takeID := out["take_id"].(string)
	f.rt.mu.Lock()
	f.rt.frame = 400
	f.rt.mu.Unlock()
	if status, again, _ := f.post(t, "/api/v1/world/stage/record_take", f.user, take, nil); status != http.StatusOK || again["take_id"] != takeID {
		t.Fatalf("record_take retry must resume the same take: %d %v", status, again)
	}
	if status, out, _ := f.post(t, "/api/v1/world/stage/record_take", f.user, map[string]any{"stage_session_id": sid, "idempotency_key": "t2", "fps": 30, "frame_count": 48}, nil); status != http.StatusUnprocessableEntity {
		t.Fatalf("non-24fps take accepted: %d %v", status, out)
	}

	// The session is still live on the same slot: replay is gated, not preemptive.
	replay := map[string]any{"project_id": f.h.project, "take_id": takeID, "idempotency_key": "rp-1", "look_reproducibility": "l2_cycles_plus_dlss5"}
	status, out, _ = f.post(t, "/api/v1/world/stage/replay_render", f.user, replay, nil)
	if status != http.StatusOK || out["awaiting_l1_release"] != true || out["status"] != "queued" {
		t.Fatalf("replay: %d %v", status, out)
	}
	plan := f.replay.plans[len(f.replay.plans)-1]
	m := plan.DLSS5Manifest
	if m == nil || m.Mode != "take_sequence" || m.Width != 1920 || m.Height != 1080 || m.Route != "route_c" || m.Purpose != "display_only" ||
		int64(len(m.EnhancerTrack)) != plan.FrameCount || plan.FrameCount != 48 || m.Passes != 2 || !plan.ForbidUE5Assets {
		t.Fatalf("route_c plan wrong: %+v", plan)
	}
	for i, e := range m.EnhancerTrack {
		if e.FrameID != int64(i) || !e.Enabled || e.Passes != 2 {
			t.Fatalf("track entry %d: %+v", i, e)
		}
	}
	raw, _ := json.Marshal(plan)
	if strings.Contains(string(raw), "split_x") {
		t.Fatal("split_x leaked into L2 replay plan")
	}
	// Look mismatch, cross-project and missing enhancer runtime fail closed.
	if status, out, _ := f.post(t, "/api/v1/world/stage/replay_render", f.user, map[string]any{"project_id": f.h.project, "take_id": takeID, "idempotency_key": "rp-2", "look_reproducibility": "l2_raw_cycles"}, nil); status != http.StatusConflict || errorCode(out) != "LOOK_REPRODUCIBILITY_MISMATCH" {
		t.Fatalf("silent look downgrade: %d %v", status, out)
	}
	otherProject := uuid.NewString()
	f.h.projects.grant(f.org, otherProject, true)
	if status, _, _ := f.post(t, "/api/v1/world/stage/replay_render", f.user, map[string]any{"project_id": otherProject, "take_id": takeID, "idempotency_key": "rp-3"}, nil); status != http.StatusNotFound {
		t.Fatalf("cross-project take visible: %d", status)
	}
	f.replay.available = false
	n := len(f.replay.plans)
	if status, out, _ := f.post(t, "/api/v1/world/stage/replay_render", f.user, map[string]any{"project_id": f.h.project, "take_id": takeID, "idempotency_key": "rp-4"}, nil); status != http.StatusServiceUnavailable || errorCode(out) != "ROUTE_RUNTIME_UNAVAILABLE" || len(f.replay.plans) != n {
		t.Fatalf("plus_dlss5 not fail-closed: %d %v", status, out)
	}
	// A19: with the persisted scheduler the enhancer runs inside the leased Cycles Pod, so plus is
	// queued (and fails closed there if NGX is missing) instead of probing a world-dlss5 route.
	if rs, ok := f.h.cp.Store.(StageReplayStore); ok {
		ssrv, _ := NewServer(ServerConfig{Store: NewMemoryJobStore(), Projects: f.h.projects, Artifacts: f.h.arts, ServiceToken: f.token, Stage: f.h.cp,
			StageReplay: f.replay, StageReplayScheduler: &ReplayScheduler{Store: rs}})
		sbiz, _ := ssrv.BusinessHandler(nil)
		sched := *f
		sched.api = sbiz
		status, out, _ := sched.post(t, "/api/v1/world/stage/replay_render", f.user, map[string]any{"project_id": f.h.project, "take_id": takeID, "idempotency_key": "rp-7"}, nil)
		routes, _ := out["routes"].([]any)
		if status != http.StatusOK || out["status"] != ReplayQueued || len(routes) != 2 || routes[1] != "dlss5_in_cycles_pod" {
			t.Fatalf("plus with the scheduler must queue in the Cycles Pod: %d %v", status, out)
		}
		job, err := rs.GetReplay(context.Background(), f.org, f.h.project, out["replay_job_id"].(string))
		var plan StageReplayPlan
		if err != nil || json.Unmarshal(job.Plan, &plan) != nil || plan.DLSS5Manifest == nil || int64(len(plan.DLSS5Manifest.EnhancerTrack)) != plan.FrameCount {
			t.Fatalf("persisted plus plan must carry the full enhancer track: %v %+v", err, plan.DLSS5Manifest)
		}
	} else {
		t.Fatal("stage store must also persist replays")
	}
	srv, _ := NewServer(ServerConfig{Store: NewMemoryJobStore(), Projects: f.h.projects, Artifacts: f.h.arts, ServiceToken: f.token, Stage: f.h.cp})
	biz, _ := srv.BusinessHandler(nil)
	bare := *f
	bare.api = biz
	if status, out, _ := bare.post(t, "/api/v1/world/stage/replay_render", f.user, map[string]any{"project_id": f.h.project, "take_id": takeID, "idempotency_key": "rp-6"}, nil); status != http.StatusServiceUnavailable {
		t.Fatalf("replay without executor: %d %v", status, out)
	}
	// Tampered artifact bytes are rejected before any submission.
	f.replay.available = true
	f.h.arts.mu.Lock()
	for k, v := range f.h.arts.content {
		if strings.Contains(string(v), takeID) {
			f.h.arts.content[k] = append([]byte{' '}, v...)
		}
	}
	f.h.arts.mu.Unlock()
	if status, out, _ := f.post(t, "/api/v1/world/stage/replay_render", f.user, map[string]any{"project_id": f.h.project, "take_id": takeID, "idempotency_key": "rp-5"}, nil); status != http.StatusConflict || len(f.replay.plans) != n {
		t.Fatalf("tampered take submitted: %d %v", status, out)
	}
}

func TestStageMCPToolsRouteExplicitly(t *testing.T) {
	f := newStageHTTPFixture(t)
	sid := f.streamingSession(t)
	call := func(rpc map[string]any) (int, map[string]any) {
		raw, _ := json.Marshal(rpc)
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer "+f.token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Organization-Id", f.org)
		req.Header.Set("X-User-Id", f.user)
		req.Header.Set("X-Request-Id", uuid.NewString())
		rec := httptest.NewRecorder()
		f.mcp.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	_, list := call(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	tools := list["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 16 {
		t.Fatalf("world-mcp must list 16 tools, got %d", len(tools))
	}
	status, out := call(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": "world.stage.enhancer.set", "arguments": map[string]any{
		"session_id": sid, "spec": map[string]any{"mode": "on", "passes": 1, "intensity": 0.5, "local_tone": 0.1, "local_structure": 0.2, "split_x": 0.5}, "expected_revision": 0, "idempotency_key": "mcp-enh",
	}}})
	res := out["result"].(map[string]any)
	if status != http.StatusOK || res["isError"] != false || res["structuredContent"].(map[string]any)["status"] != "applied" {
		t.Fatalf("world.stage.enhancer.set via MCP: %d %v", status, out)
	}
	status, out = call(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": map[string]any{"name": "world.stage.status", "arguments": map[string]any{"session_id": sid}}})
	if status != http.StatusOK || out["result"].(map[string]any)["structuredContent"].(map[string]any)["state"] != StageStreaming {
		t.Fatalf("world.stage.status via MCP: %d %v", status, out)
	}
	status, out = call(map[string]any{"jsonrpc": "2.0", "id": 4, "method": "tools/call", "params": map[string]any{"name": "world.stage.close", "arguments": map[string]any{"session_id": "stg_missing"}}})
	if status != http.StatusNotFound || out["result"].(map[string]any)["isError"] != true {
		t.Fatalf("MCP error status must be preserved: %d %v", status, out)
	}
	if status, _ := call(map[string]any{"jsonrpc": "2.0", "id": 5, "method": "tools/call", "params": map[string]any{"name": "world.stage.webrtc.session", "arguments": map[string]any{}}}); status != http.StatusNotFound {
		t.Fatalf("signaling must not be an MCP tool: %d", status)
	}
}

// A23: the director hands the seat over; the runtime gets the same seat_generation, and the
// previous director loses director-only operations.
func TestStageTransferDirectorSyncsTheRuntimeSeat(t *testing.T) {
	f := newStageHTTPFixture(t)
	sid := f.streamingSession(t)
	next := uuid.NewString()
	f.h.projects.grant(f.org, f.h.project, true)
	if status, out, _ := f.post(t, "/api/v1/world/stage/transfer_director", next, map[string]any{"stage_session_id": sid, "to_user_id": next, "idempotency_key": "seat-0"}, nil); status != http.StatusForbidden || errorCode(out) != "DIRECTOR_SEAT_REQUIRED" {
		t.Fatalf("an observer must not take the seat: %d %v", status, out)
	}
	f.rt.mu.Lock()
	f.rt.seatErr = errDependency
	f.rt.mu.Unlock()
	if status, out, _ := f.post(t, "/api/v1/world/stage/transfer_director", f.user, map[string]any{"stage_session_id": sid, "to_user_id": next, "idempotency_key": "seat-1"}, nil); status != http.StatusServiceUnavailable {
		t.Fatalf("runtime failure must be reported for retry: %d %v", status, out)
	}
	f.rt.mu.Lock()
	f.rt.seatErr = nil
	f.rt.mu.Unlock()
	status, out, _ := f.post(t, "/api/v1/world/stage/transfer_director", f.user, map[string]any{"stage_session_id": sid, "to_user_id": next, "idempotency_key": "seat-1"}, nil)
	if status != http.StatusOK || out["director_user_id"] != next {
		t.Fatalf("retry with the same key: %d %v", status, out)
	}
	gen := int64(out["seat_generation"].(float64))
	f.rt.mu.Lock()
	seats := append([]string{}, f.rt.seats...)
	f.rt.mu.Unlock()
	if len(seats) != 1 || seats[0] != fmt.Sprintf("%s/%s/%d", sid, next, gen) {
		t.Fatalf("runtime must receive the same seat generation: %v (gen %d)", seats, gen)
	}
	_, st, _ := f.post(t, "/api/v1/world/stage/status", f.user, map[string]any{"stage_session_id": sid}, nil)
	if st["seat_role"] != "observer" {
		t.Fatalf("previous director must now be an observer: %v", st["seat_role"])
	}
	spec := map[string]any{"mode": "off", "passes": 1, "intensity": 1, "local_tone": 0, "local_structure": 0, "split_x": 0.5}
	if status, out, _ := f.post(t, "/api/v1/world/stage/enhancer/set", f.user, map[string]any{"stage_session_id": sid, "spec": spec, "expected_revision": 0}, nil); status != http.StatusForbidden {
		t.Fatalf("previous director must lose enhancer control: %d %v", status, out)
	}
}
