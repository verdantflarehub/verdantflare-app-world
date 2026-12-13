package world

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const stageTestToken = "stage-facade-service-token-0123456789abcdef"
const stageUpstreamToken = "stage-upstream-service-token-0123456789abcdef"

func stageRequest(t *testing.T, h http.Handler, path, body string, mutate func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+stageTestToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Organization-Id", testID(1))
	req.Header.Set("X-User-Id", testID(2))
	req.Header.Set("X-Request-Id", testID(3))
	if mutate != nil {
		mutate(req)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func stageCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var out struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Code
}

func TestStageFacadeFailsClosedWithoutBackend(t *testing.T) {
	h, err := (&Service{}).HTTPHandler(stageTestToken)
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range StageHTTPActions {
		rec := stageRequest(t, h, "/api/v1/world/stage/"+action, `{"session_id":"stg_1"}`, nil)
		if rec.Code != http.StatusServiceUnavailable || stageCode(t, rec) != "STAGE_BACKEND_UNAVAILABLE" {
			t.Fatalf("%s: want 503 STAGE_BACKEND_UNAVAILABLE, got %d %s", action, rec.Code, rec.Body.String())
		}
	}
}

func TestStageFacadeDelegatesWithTrustedIdentityOnly(t *testing.T) {
	var seen []*http.Request
	var bodies []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		seen = append(seen, r.Clone(r.Context()))
		bodies = append(bodies, string(raw))
		w.Header().Set(StageProtocolHeader, StageProtocolValue)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/internal/v1/world/stage/open":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"code":"STAGE_RUNTIME_BUSY","message":"occupied"}}`))
		case "/internal/v1/world/stage/status":
			_, _ = w.Write([]byte(`{"session_id":"stg_1","signaling":{"rc":"pod:30010"}}`))
		case "/internal/v1/world/stage/close":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"code":"STAGE_SESSION_CLOSING","message":"sealing"}}`))
		default:
			_, _ = w.Write([]byte(`{"session_id":"stg_1","state":"streaming"}`))
		}
	}))
	defer upstream.Close()
	delegate, err := NewStageDelegate(upstream.URL, stageUpstreamToken, "")
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{}
	s.SetStageDelegate(delegate)
	h, err := s.HTTPHandler(stageTestToken)
	if err != nil {
		t.Fatal(err)
	}

	rec := stageRequest(t, h, "/api/v1/world/stage/enhancer/set", `{"session_id":"stg_1","idempotency_key":"k1","spec":{"mode":"on"}}`,
		func(r *http.Request) { r.Header.Set("Idempotency-Key", "k1") })
	if rec.Code != http.StatusOK || len(seen) != 1 {
		t.Fatalf("delegation failed: %d %s", rec.Code, rec.Body.String())
	}
	got := seen[0]
	if got.URL.Path != "/internal/v1/world/stage/enhancer/set" || got.Header.Get("Authorization") != "Bearer "+stageUpstreamToken ||
		got.Header.Get("X-Organization-Id") != testID(1) || got.Header.Get("X-User-Id") != testID(2) || got.Header.Get("Idempotency-Key") != "k1" {
		t.Fatalf("unexpected upstream request: %s %v", got.URL.Path, got.Header)
	}
	if strings.Contains(rec.Body.String(), "127.0.0.1") {
		t.Fatal("upstream address leaked")
	}

	// Upstream business errors are relayed with their status.
	busy := stageRequest(t, h, "/api/v1/world/stage/open", `{"set_revision_id":"rev_b"}`, nil)
	var envelope struct {
		Error struct{ Code, Message string }
	}
	if busy.Code != http.StatusConflict || stageCode(t, busy) != "STAGE_RUNTIME_BUSY" ||
		json.Unmarshal(busy.Body.Bytes(), &envelope) != nil || envelope.Error.Code != "STAGE_RUNTIME_BUSY" || envelope.Error.Message != "occupied" {
		t.Fatalf("open relay: %d %s", busy.Code, busy.Body.String())
	}
	if rec := stageRequest(t, h, "/api/v1/world/stage/close", `{"session_id":"stg_1"}`, nil); rec.Code != http.StatusConflict || stageCode(t, rec) != "STAGE_SESSION_CLOSING" {
		t.Fatalf("close relay: %d %s", rec.Code, rec.Body.String())
	}
	// Internal :30010 endpoints in the upstream body fail closed.
	if rec := stageRequest(t, h, "/api/v1/world/stage/status", `{"session_id":"stg_1"}`, nil); rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "30010") {
		t.Fatalf("leak guard: %d %s", rec.Code, rec.Body.String())
	}

	before := len(seen)
	for _, key := range stageForbiddenBodyKeys {
		rec := stageRequest(t, h, "/api/v1/world/stage/open", `{"project_id":"p","`+key+`":"x"}`, nil)
		if rec.Code != http.StatusBadRequest || stageCode(t, rec) != "FORBIDDEN_CLIENT_IDENTITY" {
			t.Fatalf("%s accepted: %d %s", key, rec.Code, rec.Body.String())
		}
	}
	if rec := stageRequest(t, h, "/api/v1/world/stage/open", `{"idempotency_key":"a"}`, func(r *http.Request) { r.Header.Set("Idempotency-Key", "b") }); rec.Code != http.StatusBadRequest || stageCode(t, rec) != "IDEMPOTENCY_KEY_MISMATCH" {
		t.Fatalf("idempotency mismatch accepted: %d", rec.Code)
	}
	big := `{"session_id":"stg_1","offer_sdp":"` + strings.Repeat("a", StageSignalingMaxBody) + `"}`
	if rec := stageRequest(t, h, "/api/v1/world/stage/webrtc/session", big, nil); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized signaling accepted: %d", rec.Code)
	}
	for _, path := range []string{"/api/v1/world/stage/", "/api/v1/world/stage/split_x", "/api/v1/world/stage/enhancer.set", "/api/v1/world/stage/open/x"} {
		if rec := stageRequest(t, h, path, `{}`, nil); rec.Code != http.StatusNotFound {
			t.Fatalf("%s: unknown action not rejected: %d", path, rec.Code)
		}
	}
	if rec := stageRequest(t, h, "/api/v1/world/stage/open", `[]`, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("non-object accepted: %d", rec.Code)
	}
	// Untrusted identity never reaches the backend.
	if rec := stageRequest(t, h, "/api/v1/world/stage/open", `{}`, func(r *http.Request) { r.Header.Del("X-User-Id") }); rec.Code != http.StatusForbidden {
		t.Fatalf("missing host identity accepted: %d", rec.Code)
	}
	if len(seen) != before {
		t.Fatalf("rejected requests reached upstream: %d", len(seen)-before)
	}
}

func TestStageFacadeTreatsUnmarkedUpstreamAsVersionSkew(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"NOT_FOUND","message":"Unknown route"}}`))
	}))
	defer upstream.Close()
	delegate, err := NewStageDelegate(upstream.URL, stageUpstreamToken, "")
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{}
	s.SetStageDelegate(delegate)
	h, _ := s.HTTPHandler(stageTestToken)
	rec := stageRequest(t, h, "/api/v1/world/stage/open", `{}`, nil)
	if rec.Code != http.StatusServiceUnavailable || stageCode(t, rec) != "STAGE_BACKEND_UNAVAILABLE" {
		t.Fatalf("version skew not fail-closed: %d %s", rec.Code, rec.Body.String())
	}
	upstream.Close()
	rec = stageRequest(t, h, "/api/v1/world/stage/status", `{}`, nil)
	if rec.Code != http.StatusServiceUnavailable || stageCode(t, rec) != "STAGE_BACKEND_UNAVAILABLE" {
		t.Fatalf("unreachable upstream not fail-closed: %d", rec.Code)
	}
}
