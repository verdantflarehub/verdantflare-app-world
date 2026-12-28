package main

import (
	"crypto/subtle"
	"net/http"
	"os"
	"strings"
)

const appService = ".verdantflare-app.svc.cluster.local:"

// Scheduled replay uses its own Cycles client, independent of the live
// stage and of the bridge used for direct replay.
func localReplayBackend(bridge *HTTPStageReplayExecutor, scheduler *ReplayScheduler) bool {
	const replay = "http://world-stage-replay" + appService + "8000"
	if bridge == nil || bridge.baseURL != replay {
		return false
	}
	if scheduler == nil {
		return true
	}
	cycles, _ := scheduler.Cycles.(*HTTPCyclesClient)
	files, _ := scheduler.Files.(*HTTPReplayFiles)
	return cycles != nil && cycles.h != nil && cycles.h.base == "http://world-stage-cycles"+appService+"8000" &&
		files != nil && files.h != nil && files.h.base == replay
}

func localExecutionRoutes(scheduler *GPUSchedulerClient, workers [4]*HTTPWorldMirrorClient, stage, replay bool) string {
	var routes []string
	for i, row := range []struct{ route, app, env, operator string }{
		{"route_a", "world-mirror", "WORLD_MIRROR", "WORLDMIRROR"},
		{"route_b", "world-3dgs", "WORLD_3DGS", "WORLD3DGS"},
		{"route_c", "world-dlss5", "WORLD_DLSS5", "WORLDDLSS5"},
		{"route_d", "world-capture", "WORLD_CAPTURE", "WORLDCAPTURE"},
	} {
		if scheduler == nil || scheduler.baseURL != "http://station-runtime.verdantflare-station.svc.cluster.local:5056" || workers[i] == nil {
			continue
		}
		control := "http://" + row.app + "-control" + appService + "8080"
		explicit := strings.TrimRight(strings.TrimSpace(os.Getenv(row.env+"_CONTROL_URL")), "/")
		if workers[i].baseURL == "http://"+row.app+appService+"8000" && (explicit == "" || explicit == control) && os.Getenv(row.operator+"_OPERATOR_MCP_URL") == control+"/mcp" {
			routes = append(routes, row.route)
		}
	}
	runtime := "http://world-stage-ue5" + appService + "8000"
	if stage && os.Getenv("WORLD_STAGE_UE5_CONTROL_URL") == "http://world-stage-ue5-control"+appService+"8080" &&
		os.Getenv("WORLD_STAGE_UE5_SUPERVISOR_URL") == runtime && os.Getenv("WORLD_STAGE_UE5_RC_URL") == runtime &&
		os.Getenv("WORLD_STAGE_REPLAY_URL") == "http://world-stage-replay"+appService+"8000" {
		routes = append(routes, "stage")
		if replay && workers[2] != nil && workers[2].baseURL == "http://world-dlss5"+appService+"8000" && os.Getenv("WORLDDLSS5_OPERATOR_MCP_URL") == "http://world-dlss5-control"+appService+"8080/mcp" {
			routes = append(routes, "replay")
		}
	}
	return strings.Join(routes, ",")
}

func privateHealth(health http.Handler, token, routes string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token != "" && len(r.Header.Values("Authorization")) == 1 && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) == 1 {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-World-Local-Routes", routes)
		}
		health.ServeHTTP(w, r)
	})
}
