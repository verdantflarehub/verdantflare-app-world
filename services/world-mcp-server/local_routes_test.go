package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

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
