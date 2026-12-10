package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorldStageUE5ControlIdentityAndNoOwnTools(t *testing.T) {
	srv := newWorldStageUE5Server(func(string) string { return "" })
	if srv.Spec.AppID != "world-stage-ue5" || srv.Spec.EffectiveServiceName() != "world-stage-ue5-control" {
		t.Fatal("identity", srv.Spec)
	}
	if srv.LeaseProxy != nil {
		t.Fatal("lease proxy configured without GPU_SCHEDULER_URL")
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":"1","method":"tools/list"}`)))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"tools":[]`) {
		t.Fatalf("tools/list: %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "world-stage-ue5") {
		t.Fatal("healthz", w.Body.String())
	}
}

func TestWorldStageUE5ControlProxiesLeaseAsItself(t *testing.T) {
	var holder, auth string
	var body map[string]any
	sched := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		holder, auth = r.Header.Get("X-GPU-Holder-App-Id"), r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		_, _ = w.Write([]byte(`{"lease_id":"l","state":"leased","fencing_token":9,"gpu_uuids":["GPU-1"],"version":2}`))
	}))
	defer sched.Close()
	tok := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(tok, []byte("projected-sa"), 0o600)
	env := map[string]string{"GPU_SCHEDULER_URL": sched.URL, "GPU_SCHEDULER_TOKEN_PATH": tok}
	srv := newWorldStageUE5Server(func(k string) string { return env[k] })
	srv.StudioToken = "service-token-for-world-mcp-0001"
	req := httptest.NewRequest(http.MethodPost, "/api/v1/leases/acquire", bytes.NewBufferString(`{"idempotency_key":"stage-acquire-1","card_count":1}`))
	req.Header.Set("Authorization", "Bearer service-token-for-world-mcp-0001")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK || holder != "world-stage-ue5" || body["holder_app_id"] != "world-stage-ue5" || auth != "Bearer projected-sa" {
		t.Fatalf("code=%d holder=%q body=%v auth=%q", w.Code, holder, body, auth)
	}
}
