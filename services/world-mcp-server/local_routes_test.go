package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestLocalReplayBackend(t *testing.T) {
	const local = "http://world-stage-replay" + appService + "8000"
	bridge := &HTTPStageReplayExecutor{baseURL: local}
	cycles := &HTTPCyclesClient{h: &stageReplayHTTP{base: "http://world-stage-cycles" + appService + "8000"}}
	files := &HTTPReplayFiles{h: &stageReplayHTTP{base: local}}
	scheduler := &ReplayScheduler{Cycles: cycles, Files: files}
	if !localReplayBackend(bridge, nil) || !localReplayBackend(bridge, scheduler) {
		t.Fatal("expected local direct and scheduled replay")
	}
	if localReplayBackend(nil, scheduler) || localReplayBackend(bridge, &ReplayScheduler{}) {
		t.Fatal("missing backend counted as local")
	}
	files.h.base = "https://outside.invalid"
	if localReplayBackend(bridge, scheduler) {
		t.Fatal("external replay files counted as local")
	}
	files.h.base = local
	cycles.h.base = "https://outside.invalid"
	if localReplayBackend(bridge, scheduler) {
		t.Fatal("external Cycles counted as local")
	}
	bridge.baseURL = "https://outside.invalid"
	if localReplayBackend(bridge, nil) {
		t.Fatal("external direct replay counted as local")
	}
}

func TestPrivateExecutionHealth(t *testing.T) {
	t.Setenv("WORLD_MIRROR_CONTROL_URL", "")
	t.Setenv("WORLDMIRROR_OPERATOR_MCP_URL", "http://world-mirror-control"+appService+"8080/mcp")
	scheduler := &GPUSchedulerClient{baseURL: "http://station-runtime.verdantflare-station.svc.cluster.local:5056"}
	workers := [4]*HTTPWorldMirrorClient{{baseURL: "http://world-mirror" + appService + "8000"}}
	routes := localExecutionRoutes(scheduler, workers, false, false)
	if routes != "route_a" {
		t.Fatal(routes)
	}
	t.Setenv("WORLD_MIRROR_CONTROL_URL", "https://external.invalid")
	if localExecutionRoutes(scheduler, workers, false, false) != "" {
		t.Fatal("external control counted as internal")
	}
	h := privateHealth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }), "test", routes)
	for _, key := range []string{"test", "other", ""} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/healthz", nil)
		r.Header.Set("Authorization", "Bearer "+key)
		h.ServeHTTP(w, r)
		if w.Code != 204 || (w.Header().Get("X-World-Local-Routes") == "route_a") != (key == "test") {
			t.Fatal("health metadata")
		}
	}
}
