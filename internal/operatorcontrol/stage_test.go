package operatorcontrol

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const testStudioToken = "stage-service-token-0123456789abcdef"

type recordedSchedulerCall struct {
	method, path, auth, holder string
	body                       map[string]any
	query                      string
}

func stageProxyFixture(t *testing.T) (*Server, *[]recordedSchedulerCall, string) {
	t.Helper()
	var mu sync.Mutex
	calls := []recordedSchedulerCall{}
	sched := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		calls = append(calls, recordedSchedulerCall{r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("X-GPU-Holder-App-Id"), body, r.URL.RawQuery})
		mu.Unlock()
		status := http.StatusOK
		if strings.HasSuffix(r.URL.Path, "/acquire") {
			status = http.StatusAccepted
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"lease_id":"lease-1","state":"queued","version":1}`))
	}))
	t.Cleanup(sched.Close)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("sa-token-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(WorldStageUE5Spec())
	srv.StudioToken = testStudioToken
	srv.LeaseProxy = &LeaseProxy{SchedulerURL: sched.URL, HolderAppID: "world-stage-ue5", TokenPath: tokenFile}
	return srv, &calls, tokenFile
}

func doStage(srv *Server, method, path, body string, bearer bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	if bearer {
		req.Header.Set("Authorization", "Bearer "+testStudioToken)
	}
	req.Header.Set("X-GPU-Holder-App-Id", "world-mcp")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

func TestWorldStageUE5SpecHasNoOwnMCPTools(t *testing.T) {
	spec := WorldStageUE5Spec()
	if spec.AppID != "world-stage-ue5" || spec.GPUCount != 1 || spec.EffectiveServiceName() != "world-stage-ue5-control" || len(spec.EffectiveTools()) != 0 {
		t.Fatalf("spec %+v", spec)
	}
	srv := NewServer(spec)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":"1","method":"tools/list"}`)))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"tools":[]`) {
		t.Fatal("tools/list", w.Body.String())
	}
	call := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":"2","method":"tools/call","params":{"name":"","arguments":{}}}`))
	call.Header.Set("X-User-Id", "u")
	call.Header.Set("X-Organization-Id", "o")
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, call)
	if w.Code != http.StatusNotFound {
		t.Fatal("empty tool name callable", w.Code)
	}
	bundle, err := srv.StudioBundle()
	if err != nil || strings.Contains(string(bundle.RegistrationJSON), `"mcp"`) {
		t.Fatal("stage registration should carry no MCP block", err)
	}
	// Existing operators keep their single tool.
	for _, s := range []OperatorSpec{WorldMirrorSpec(), World3DGSSpec(), WorldDLSS5Spec()} {
		b, err := NewServer(s).StudioBundle()
		if err != nil || !strings.Contains(string(b.RegistrationJSON), s.Tool.Name) {
			t.Fatal("existing operator registration changed", s.AppID)
		}
	}
}

func TestLeaseProxyForcesHolderAndUsesOwnCredential(t *testing.T) {
	srv, calls, tokenFile := stageProxyFixture(t)
	w := doStage(srv, http.MethodPost, "/api/v1/leases/acquire", `{"idempotency_key":"k","card_count":1}`, true)
	if w.Code != http.StatusAccepted {
		t.Fatal("202 queued must pass through unchanged", w.Code, w.Body.String())
	}
	c := (*calls)[0]
	if c.path != "/internal/v1/gpu-scheduler/leases/acquire" || c.holder != "world-stage-ue5" || c.body["holder_app_id"] != "world-stage-ue5" || c.auth != "Bearer sa-token-v1" {
		t.Fatalf("acquire not re-identified: %+v", c)
	}
	// Projected token rotation is picked up on the next request.
	_ = os.WriteFile(tokenFile, []byte("sa-token-v2"), 0o600)
	for _, tc := range []struct{ method, path, body, upstream string }{
		{http.MethodGet, "/api/v1/leases/lease-1", "", "/internal/v1/gpu-scheduler/leases/lease-1"},
		{http.MethodPost, "/api/v1/leases/lease-1/bind-target", `{"fencing_token":3}`, "/internal/v1/gpu-scheduler/leases/lease-1/bind-target"},
		{http.MethodPost, "/api/v1/leases/lease-1/heartbeat", `{"fencing_token":3}`, "/internal/v1/gpu-scheduler/leases/lease-1/heartbeat"},
		{http.MethodPost, "/api/v1/leases/lease-1/release", `{"fencing_token":3,"worker_settled":true,"reclaim_mode":"container_exited"}`, "/internal/v1/gpu-scheduler/leases/lease-1/release"},
	} {
		if w := doStage(srv, tc.method, tc.path, tc.body, true); w.Code != http.StatusOK {
			t.Fatal(tc.path, w.Code, w.Body.String())
		}
		last := (*calls)[len(*calls)-1]
		if last.path != tc.upstream || last.auth != "Bearer sa-token-v2" || last.holder != "world-stage-ue5" {
			t.Fatalf("%s forwarded as %+v", tc.path, last)
		}
	}
	if rel := (*calls)[len(*calls)-1]; rel.body["reclaim_mode"] != "container_exited" || rel.body["worker_settled"] != true {
		t.Fatal("release body altered", rel.body)
	}
}

func TestLeaseProxyRejectsForgedHolderUnauthenticatedAndUnknownRoutes(t *testing.T) {
	srv, calls, _ := stageProxyFixture(t)
	if w := doStage(srv, http.MethodPost, "/api/v1/leases/acquire", `{"holder_app_id":"world-mcp"}`, true); w.Code != http.StatusForbidden {
		t.Fatal("forged holder accepted", w.Code)
	}
	if w := doStage(srv, http.MethodPost, "/api/v1/leases/acquire", `{}`, false); w.Code != http.StatusForbidden {
		t.Fatal("unauthenticated acquire accepted", w.Code)
	}
	for _, path := range []string{"/api/v1/leases/lease-1/downgrade", "/api/v1/leases/../admin", "/api/v1/leases/lease-1/release/extra", "/api/v1/leases"} {
		if w := doStage(srv, http.MethodPost, path, `{}`, true); w.Code != http.StatusNotFound {
			t.Fatal("unsupported route forwarded", path, w.Code)
		}
	}
	if w := doStage(srv, http.MethodPost, "/api/v1/leases/acquire", `[1,2]`, true); w.Code != http.StatusBadRequest {
		t.Fatal("non-object body forwarded", w.Code)
	}
	if w := doStage(srv, http.MethodPost, "/api/v1/leases/acquire", `{} {}`, true); w.Code != http.StatusBadRequest {
		t.Fatal("multi-document body forwarded", w.Code)
	}
	if len(*calls) != 0 {
		t.Fatal("rejected requests reached the scheduler", len(*calls))
	}
	unconfigured := NewServer(WorldStageUE5Spec())
	unconfigured.StudioToken = testStudioToken
	if w := doStage(unconfigured, http.MethodGet, "/api/v1/leases/lease-1", "", true); w.Code != http.StatusServiceUnavailable {
		t.Fatal("unconfigured proxy", w.Code)
	}
}

func TestNewLeaseProxyFromEnv(t *testing.T) {
	if NewLeaseProxyFromEnv("world-stage-ue5", func(string) string { return "" }) != nil {
		t.Fatal("proxy configured without scheduler URL")
	}
	env := map[string]string{"GPU_SCHEDULER_URL": "http://station-runtime:5056/", "GPU_SCHEDULER_TOKEN_PATH": "/var/run/secrets/scheduler/token"}
	p := NewLeaseProxyFromEnv("world-stage-ue5", func(k string) string { return env[k] })
	if p == nil || p.SchedulerURL != "http://station-runtime:5056" || p.HolderAppID != "world-stage-ue5" || p.TokenPath == "" {
		t.Fatalf("proxy %+v", p)
	}
	if _, err := p.bearer(); err == nil {
		t.Fatal("missing token file produced a credential")
	}
}

func TestHoldProxyForcesHolderAndLimitsRoutes(t *testing.T) {
	srv, calls, _ := stageProxyFixture(t)
	if w := doStage(srv, http.MethodPost, "/api/v1/holds", `{"idempotency_key":"h1","budget_mib":29492}`, true); w.Code != http.StatusOK {
		t.Fatal("create", w.Code, w.Body.String())
	}
	c := (*calls)[0]
	if c.path != "/internal/v1/gpu-scheduler/holds" || c.body["holder_app_id"] != "world-stage-ue5" || c.holder != "world-stage-ue5" {
		t.Fatalf("create not re-identified: %+v", c)
	}
	for _, tc := range []struct{ method, path, upstream, query string }{
		{http.MethodGet, "/api/v1/holds?state=active&holder_app_id=other", "/internal/v1/gpu-scheduler/holds", "holder_app_id=world-stage-ue5&state=active"},
		{http.MethodGet, "/api/v1/holds/suggest?config_key=rev-1", "/internal/v1/gpu-scheduler/holds/suggest", "config_key=rev-1&holder_app_id=world-stage-ue5"},
		{http.MethodGet, "/api/v1/holds/hold-1", "/internal/v1/gpu-scheduler/holds/hold-1", "series=false"},
	} {
		if w := doStage(srv, tc.method, tc.path, "", true); w.Code != http.StatusOK {
			t.Fatal(tc.path, w.Code)
		}
		last := (*calls)[len(*calls)-1]
		if last.path != tc.upstream || last.query != tc.query {
			t.Fatalf("%s forwarded as %+v", tc.path, last)
		}
	}
	if w := doStage(srv, http.MethodPost, "/api/v1/holds/hold-1/release", `{"actor_user_id":"u"}`, true); w.Code != http.StatusOK || (*calls)[len(*calls)-1].path != "/internal/v1/gpu-scheduler/holds/hold-1/release" {
		t.Fatal("release", w.Code)
	}
	before := len(*calls)
	if w := doStage(srv, http.MethodPost, "/api/v1/holds", `{"holder_app_id":"app-video"}`, true); w.Code != http.StatusForbidden {
		t.Fatal("forged holder accepted", w.Code)
	}
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/holds/hold-1/force-clear"},
		{http.MethodPatch, "/api/v1/holds/hold-1"},
		{http.MethodPost, "/api/v1/holds/../leases"},
	} {
		if w := doStage(srv, tc.method, tc.path, `{}`, true); w.Code != http.StatusNotFound {
			t.Fatal("administrator route exposed to the operator", tc.path, w.Code)
		}
	}
	if w := doStage(srv, http.MethodGet, "/api/v1/holds", "", false); w.Code != http.StatusForbidden {
		t.Fatal("unauthenticated list", w.Code)
	}
	if len(*calls) != before {
		t.Fatal("rejected requests reached the scheduler")
	}
}
