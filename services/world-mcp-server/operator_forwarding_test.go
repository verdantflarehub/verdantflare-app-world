package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/verdantflarehub/verdantflare-app-world/internal/operatorcontrol"
)

func TestWorldMCPOperatorForwardingAllThreeRoutesZeroScaleZeroLeaseAndStopGate(t *testing.T) {
	orgID := uuid.Must(uuid.NewV7()).String()
	userID := uuid.Must(uuid.NewV7()).String()
	projID := uuid.Must(uuid.NewV7()).String()
	revID := uuid.Must(uuid.NewV7()).String()
	storeID := uuid.Must(uuid.NewV7()).String()
	fileID := uuid.Must(uuid.NewV7()).String()
	artID := uuid.Must(uuid.NewV7()).String()
	verID := uuid.Must(uuid.NewV7()).String()

	projTok := strings.Repeat("p", 40)
	artTok := strings.Repeat("a", 40)
	schedTok := strings.Repeat("g", 40)
	svcTok := strings.Repeat("s", 40)

	projSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(realAppProjectOpenSample(projID, revID, storeID, fileID, artID, verID, true))
	}))
	defer projSrv.Close()

	artSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer artSrv.Close()

	schedCalls := 0
	schedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		schedCalls++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer schedSrv.Close()

	stoppedMirror := false
	mirrorOp := operatorcontrol.NewServer(operatorcontrol.WorldMirrorSpec())
	mirrorOp.IsStopped = func(context.Context) bool { return stoppedMirror }
	mirrorSrv := httptest.NewServer(mirrorOp)
	defer mirrorSrv.Close()

	gsOp := operatorcontrol.NewServer(operatorcontrol.World3DGSSpec())
	gsSrv := httptest.NewServer(gsOp)
	defer gsSrv.Close()

	dlssOp := operatorcontrol.NewServer(operatorcontrol.WorldDLSS5Spec())
	dlssSrv := httptest.NewServer(dlssOp)
	defer dlssSrv.Close()

	projCli, _ := NewHTTPProjectClient(projSrv.URL, projTok, "")
	artCli, _ := NewHTTPArtifactClient(artSrv.URL, artTok, "")
	schedCli, _ := NewGPUSchedulerClient(schedSrv.URL, schedTok, "")
	scaler := &recordingScaler{}

	srv, err := NewServer(ServerConfig{
		Store:        NewMemoryJobStore(),
		Projects:     projCli,
		Artifacts:    artCli,
		Worker:       &Worker{scheduler: schedCli, scaler: scaler, cyclesScaler: scaler, dlssScaler: scaler},
		ServiceToken: svcTok,
		AutoDispatch: true,
		OperatorMCPURLs: map[string]string{
			"route_a": mirrorSrv.URL + "/mcp",
			"route_b": gsSrv.URL + "/mcp",
			"route_c": dlssSrv.URL + "/mcp",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mcpHandler := srv.MCPHandler()

	cases := []struct {
		route string
		tool  string
		appID string
	}{
		{"route_a", "worldmirror.reconstruct", "world-mirror"},
		{"route_b", "world3dgs.reconstruct", "world-3dgs"},
		{"route_c", "worlddlss5.enhance", "world-dlss5"},
	}

	for _, tc := range cases {
		reqID := uuid.Must(uuid.NewV7()).String()
		rpcPayload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      reqID,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "world.reconstruct",
				"arguments": map[string]any{
					"project_id":        projID,
					"prior_revision_id": revID,
					"route":             tc.route,
					"input_file_ids":    []string{fileID},
					"idempotency_key":   "idem-" + tc.route,
				},
			},
		})
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(rpcPayload))
		req.Header.Set("Authorization", "Bearer "+svcTok)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-User-Id", userID)
		req.Header.Set("X-Organization-Id", orgID)
		req.Header.Set("X-Request-Id", reqID)
		w := httptest.NewRecorder()
		mcpHandler.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s forward failed: %d %s", tc.route, w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), `"canonical_tool":"`+tc.tool+`"`) || !strings.Contains(w.Body.String(), `"deprecated_alias":true`) {
			t.Fatalf("%s missing canonical_tool/deprecated_alias: %s", tc.route, w.Body.String())
		}
	}

	if len(scaler.calls) != 0 || schedCalls != 0 {
		t.Fatalf("world-mcp must NOT scale K8s or acquire GPU leases when forwarding: scales=%v schedCalls=%d", scaler.calls, schedCalls)
	}

	// Verify APP_STOPPED pass-through
	stoppedMirror = true
	reqID := uuid.Must(uuid.NewV7()).String()
	stopPayload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      reqID,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "world.reconstruct",
			"arguments": map[string]any{
				"project_id":        projID,
				"prior_revision_id": revID,
				"route":             "route_a",
				"input_file_ids":    []string{fileID},
				"idempotency_key":   "idem-stopped",
			},
		},
	})
	reqStop := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(stopPayload))
	reqStop.Header.Set("Authorization", "Bearer "+svcTok)
	reqStop.Header.Set("Content-Type", "application/json")
	reqStop.Header.Set("X-User-Id", userID)
	reqStop.Header.Set("X-Organization-Id", orgID)
	reqStop.Header.Set("X-Request-Id", reqID)
	wStop := httptest.NewRecorder()
	mcpHandler.ServeHTTP(wStop, reqStop)
	if wStop.Code != http.StatusConflict || !strings.Contains(wStop.Body.String(), "APP_STOPPED") {
		t.Fatalf("expected 409 APP_STOPPED pass-through, got %d %s", wStop.Code, wStop.Body.String())
	}
}
