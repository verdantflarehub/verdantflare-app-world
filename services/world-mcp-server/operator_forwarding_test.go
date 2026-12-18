package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/verdantflarehub/verdantflare-app-world/internal/operatorcontrol"
)

type fakeEngineForwarder struct {
	mu      sync.Mutex
	warmed  []string
	reclaim []string
}

func (f *fakeEngineForwarder) Forward(_ context.Context, method, subPath string, body []byte) (int, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	base, _, _ := strings.Cut(strings.TrimLeft(subPath, "/"), "?")
	switch {
	case method == http.MethodPost && base == "warm":
		f.warmed = append(f.warmed, string(body))
		return http.StatusOK, []byte(`{"status":"warming"}`), nil
	case method == http.MethodPost && base == "reclaim":
		f.reclaim = append(f.reclaim, string(body))
		return http.StatusOK, []byte(`{"appId":"test","workerSettled":true,"scaledToZero":true}`), nil
	case method == http.MethodGet && base == "status":
		return http.StatusOK, []byte(`{"appId":"test","deployment":"test","desiredReplicas":0,"readyReplicas":0}`), nil
	default:
		return http.StatusNotFound, []byte(`{"code":"NOT_FOUND"}`), nil
	}
}

func newControlProxyTestServer(t *testing.T, spec operatorcontrol.OperatorSpec, schedURL, studioTok string) (*httptest.Server, *fakeEngineForwarder) {
	t.Helper()
	fwd := &fakeEngineForwarder{}
	srv := operatorcontrol.NewServer(spec)
	srv.StudioToken = studioTok
	srv.Runtime = fwd
	srv.LeaseProxy = &operatorcontrol.LeaseProxy{
		SchedulerURL: schedURL,
		HolderAppID:  spec.AppID,
		Token:        "projected-sa-token-" + spec.AppID,
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts, fwd
}

// TestWorldMCPAllFourRoutesWriteJobTableVisibleOnDashboardAndExecuteViaControlProxy
// is the regression test for bug_20261218_world-reconstruct-operator-forwarding-dead-end
// and T1.2 r2 Phase A (route_a, route_b, route_c, route_d).
func TestWorldMCPAllFourRoutesWriteJobTableVisibleOnDashboardAndExecuteViaControlProxy(t *testing.T) {
	orgID := uuid.Must(uuid.NewV7()).String()
	userID := uuid.Must(uuid.NewV7()).String()
	projID := uuid.Must(uuid.NewV7()).String()
	revID := uuid.Must(uuid.NewV7()).String()
	storeID := uuid.Must(uuid.NewV7()).String()
	svcTok := strings.Repeat("s", 40)
	projTok := strings.Repeat("p", 40)
	artTok := strings.Repeat("a", 40)
	ctrlTok := strings.Repeat("c", 40)

	spzData := makeValidSPZv2(16)
	spzSum := sha256.Sum256(spzData)
	spzHex := hex.EncodeToString(spzSum[:])
	glbData := makeValidGLB(true)
	glbSum := sha256.Sum256(glbData)
	glbHex := hex.EncodeToString(glbSum[:])
	pngData := []byte("\x89PNG\r\n\x1a\nfake-png-payload")
	pngSum := sha256.Sum256(pngData)
	pngHex := hex.EncodeToString(pngSum[:])

	fileManifest := uuid.Must(uuid.NewV7()).String()
	fileShard := uuid.Must(uuid.NewV7()).String()
	artManifest := uuid.Must(uuid.NewV7()).String()
	verManifest := uuid.Must(uuid.NewV7()).String()
	artShard := uuid.Must(uuid.NewV7()).String()
	verShard := uuid.Must(uuid.NewV7()).String()

	manifestBytes := []byte(`{"route":"route_d","units":"meters","frames":[{"frame_id":"f0","source":"real_capture","sha256":"` + strings.Repeat("0", 64) + `","path":"frames/f0.jpg","held_out":false}]}`)
	shardBytes := []byte("fake-tar-shard-bytes")

	projSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"project_id": projID, "revision_id": revID, "head_revision_id": revID, "can_write": true,
			"manifest": map[string]any{
				"schema_version": 1, "kind": "project", "project_id": projID,
				"files": []map[string]any{
					{"file_id": fileManifest, "path": "capture/manifest.json", "role": "manifest", "content_ref": map[string]any{"store_id": storeID, "artifact_id": artManifest, "version_id": verManifest}},
					{"file_id": fileShard, "path": "capture/frames_000.tar", "role": "frame_bundle", "content_ref": map[string]any{"store_id": storeID, "artifact_id": artShard, "version_id": verShard}},
				},
			},
		})
	}))
	defer projSrv.Close()

	var artMu sync.Mutex
	uploadedBlobs := map[string][]byte{}
	artSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, verManifest):
			_, _ = w.Write(manifestBytes)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, verShard):
			_, _ = w.Write(shardBytes)
		case r.Method == http.MethodPost && r.URL.Path == "/v2/artifacts/uploads":
			var req struct {
				WriteID string `json:"write_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			upID := "up-" + req.WriteID
			_ = json.NewEncoder(w).Encode(map[string]any{
				"upload_id":    upID,
				"content_path": "/v2/artifacts/uploads/" + upID + "/content",
				"state":        "prepared",
			})
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/v2/artifacts/uploads/") && strings.HasSuffix(r.URL.Path, "/content"):
			b, _ := io.ReadAll(r.Body)
			artMu.Lock()
			uploadedBlobs[r.URL.Path] = b
			artMu.Unlock()
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v2/artifacts/uploads/") && strings.HasSuffix(r.URL.Path, "/commit"):
			artID := uuid.Must(uuid.NewV7()).String()
			verID := uuid.Must(uuid.NewV7()).String()
			upKey := strings.TrimSuffix(r.URL.Path, "/commit") + "/content"
			artMu.Lock()
			b := uploadedBlobs[upKey]
			artMu.Unlock()
			sum := sha256.Sum256(b)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"store_id": storeID, "artifact_id": artID, "version_id": verID,
				"size": len(b), "sha256": hex.EncodeToString(sum[:]),
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer artSrv.Close()

	var schedMu sync.Mutex
	holdersAcquired := map[string]int{}
	holdersReleased := map[string]int{}
	leaseSeq := 0
	schedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		holder := r.Header.Get("X-GPU-Holder-App-Id")
		schedMu.Lock()
		defer schedMu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/acquire"):
			leaseSeq++
			holdersAcquired[holder]++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"lease_id":      "lease-" + holder,
				"state":         "leased",
				"holder_app_id": holder,
				"node_uid":      "node-5090",
				"gpu_uuids":     []string{"GPU-5090-0"},
				"fencing_token": leaseSeq,
				"version":       1,
			})
		case strings.HasSuffix(r.URL.Path, "/bind-target"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"lease_id":      "lease-" + holder,
				"state":         "running",
				"holder_app_id": holder,
				"gpu_uuids":     []string{"GPU-5090-0"},
				"fencing_token": 1,
				"version":       2,
			})
		case strings.HasSuffix(r.URL.Path, "/release"):
			holdersReleased[holder]++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"lease_id": "lease-" + holder,
				"state":    "released",
				"version":  3,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer schedSrv.Close()

	sharedDir := t.TempDir()
	var seenSharedDir string
	var seenSharedFileExists bool

	makeFakeEngine := func(routeName string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/health":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": "ok",
					"runtime_identity": map[string]any{
						"pod_uid":      "pod-" + routeName,
						"container_id": "ctr-" + routeName,
						"boot_id":      "boot-1",
					},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/v1/reconstruct":
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if routeName == "route_d" {
					seenSharedDir, _ = body["shared_inputs_dir"].(string)
					rel := strings.TrimPrefix(seenSharedDir, "world-capture-inputs/")
					if _, err := os.Stat(filepath.Join(sharedDir, rel, "capture", "frames_000.tar")); err == nil {
						seenSharedFileExists = true
					}
				}
				files := []map[string]any{
					{"path": "scene.spz", "role": "world_splat", "mime": "model/spz", "size": len(spzData), "sha256": spzHex},
				}
				res := map[string]any{
					"engine_version":     "fake-" + routeName,
					"elapsed_sec":        1.2,
					"peak_vram_mib":      4096.0,
					"spz_bytes":          len(spzData),
					"spz_sha256":         spzHex,
					"exported_gaussians": 16,
					"mean_held_out_psnr": 28.0,
				}
				if routeName == "route_b" {
					files = append(files, map[string]any{"path": "scene.glb", "role": "geometry", "mime": "model/gltf-binary", "size": len(glbData), "sha256": glbHex})
				} else if routeName == "route_c" {
					res["purpose"] = "display_only"
					files = []map[string]any{{"path": "enhanced_00.png", "role": "display_frame", "mime": "image/png", "size": len(pngData), "sha256": pngHex}}
				} else if routeName == "route_d" {
					files = append(files,
						map[string]any{"path": "scene_raw.glb", "role": "mesh_draft", "mime": "model/gltf-binary", "size": len(glbData), "sha256": glbHex},
						map[string]any{"path": "held_out/cmp_00.png", "role": "held_out_comparison", "mime": "image/png", "size": len(pngData), "sha256": pngHex},
					)
					res["mean_held_out_psnr"] = 20.41
					res["capture_audit"] = map[string]any{
						"sfm_same_submodel": true,
						"train_metrics":     map[string]any{"mean_psnr_db": 24.22, "mean_ssim": 0.90},
						"held_out_metrics":  map[string]any{"mean_psnr_db": 20.41, "mean_ssim": 0.84, "mean_lpips": 0.29},
					}
				}
				res["files"] = files
				_ = json.NewEncoder(w).Encode(map[string]any{
					"task_id":        "task-" + routeName,
					"status":         "completed",
					"worker_settled": true,
					"gpu_epoch":      1,
					"result":         res,
				})
			case strings.HasPrefix(r.URL.Path, "/v1/tasks/task-"+routeName+"/files/"):
				fname := strings.TrimPrefix(r.URL.Path, "/v1/tasks/task-"+routeName+"/files/")
				switch {
				case strings.HasSuffix(fname, ".spz"):
					_, _ = w.Write(spzData)
				case strings.HasSuffix(fname, ".glb"):
					_, _ = w.Write(glbData)
				default:
					_, _ = w.Write(pngData)
				}
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
	}

	engA := makeFakeEngine("route_a")
	defer engA.Close()
	engB := makeFakeEngine("route_b")
	defer engB.Close()
	engC := makeFakeEngine("route_c")
	defer engC.Close()
	engD := makeFakeEngine("route_d")
	defer engD.Close()

	ctrlSrvA, fwdA := newControlProxyTestServer(t, operatorcontrol.WorldMirrorSpec(), schedSrv.URL, ctrlTok)
	ctrlSrvB, fwdB := newControlProxyTestServer(t, operatorcontrol.World3DGSSpec(), schedSrv.URL, ctrlTok)
	ctrlSrvC, fwdC := newControlProxyTestServer(t, operatorcontrol.WorldDLSS5Spec(), schedSrv.URL, ctrlTok)
	ctrlSrvD, fwdD := newControlProxyTestServer(t, operatorcontrol.WorldCaptureSpec(), schedSrv.URL, ctrlTok)

	cliA, _ := NewHTTPWorldMirrorClient(engA.URL, "")
	cliB, _ := NewHTTPWorldMirrorClient(engB.URL, "")
	cliC, _ := NewHTTPWorldMirrorClient(engC.URL, "")
	cliD, _ := NewHTTPWorldMirrorClient(engD.URL, "")

	proxyA, _ := NewHTTPStageControlClient(ctrlSrvA.URL, ctrlTok, "")
	proxyB, _ := NewHTTPStageControlClient(ctrlSrvB.URL, ctrlTok, "")
	proxyC, _ := NewHTTPStageControlClient(ctrlSrvC.URL, ctrlTok, "")
	proxyD, _ := NewHTTPStageControlClient(ctrlSrvD.URL, ctrlTok, "")

	projCli, _ := NewHTTPProjectClient(projSrv.URL, projTok, "")
	artCli, _ := NewHTTPArtifactClient(artSrv.URL, artTok, "")
	k8sScaler := &recordingScaler{}

	store := NewMemoryJobStore()
	worker := &Worker{
		store:              store,
		projects:           projCli,
		artifacts:          artCli,
		mirror:             cliA,
		scaler:             k8sScaler,
		cycles:             cliB,
		cyclesScaler:       k8sScaler,
		dlss:               cliC,
		dlssScaler:         k8sScaler,
		capture:            cliD,
		captureScaler:      k8sScaler,
		sharedWorkspaceDir: sharedDir,
		controls: map[string]OperatorControlProxy{
			"route_a": proxyA,
			"route_b": proxyB,
			"route_c": proxyC,
			"route_d": proxyD,
		},
	}

	srv, err := NewServer(ServerConfig{
		Store:        store,
		Projects:     projCli,
		Artifacts:    artCli,
		Worker:       worker,
		ServiceToken: svcTok,
		AutoDispatch: true,
		// Keep OperatorMCPURLs populated (matching 5090 dev config) to prove
		// world.reconstruct no longer short-circuits to dead-end operator forwarding.
		OperatorMCPURLs: map[string]string{
			"route_a": ctrlSrvA.URL + "/mcp",
			"route_b": ctrlSrvB.URL + "/mcp",
			"route_c": ctrlSrvC.URL + "/mcp",
			"route_d": ctrlSrvD.URL + "/mcp",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mcpHandler := srv.MCPHandler()
	apiHandler := srv.apiHandler()

	callMCP := func(tool string, args map[string]any) (int, map[string]any) {
		reqID := uuid.Must(uuid.NewV7()).String()
		body, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      reqID,
			"method":  "tools/call",
			"params":  map[string]any{"name": tool, "arguments": args},
		})
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+svcTok)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-User-Id", userID)
		req.Header.Set("X-Organization-Id", orgID)
		req.Header.Set("X-Request-Id", reqID)
		w := httptest.NewRecorder()
		mcpHandler.ServeHTTP(w, req)
		var outer struct {
			Result struct {
				StructuredContent map[string]any `json:"structuredContent"`
			} `json:"result"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &outer)
		return w.Code, outer.Result.StructuredContent
	}

	jobIDs := map[string]string{}
	for _, route := range []string{"route_a", "route_b", "route_c", "route_d"} {
		code, res := callMCP("world.reconstruct", map[string]any{
			"project_id":        projID,
			"prior_revision_id": revID,
			"route":             route,
			"input_file_ids":    []string{fileManifest, fileShard},
			"idempotency_key":   "idem-e2e-" + route,
		})
		if code != http.StatusOK {
			t.Fatalf("%s submit failed: code=%d res=%v", route, code, res)
		}
		jid, _ := res["job_id"].(string)
		if !validUUID(jid) {
			t.Fatalf("%s expected UUID job_id written to world_mcp.reconstruct_jobs, got %q", route, jid)
		}
		jobIDs[route] = jid
	}

	// Wait for all 4 routes to converge to succeeded
	deadline := time.Now().Add(5 * time.Second)
	for _, route := range []string{"route_a", "route_b", "route_c", "route_d"} {
		for {
			_, st := callMCP("world.job_status", map[string]any{"job_id": jobIDs[route]})
			if st["state"] == "succeeded" {
				break
			}
			if st["state"] == "failed" {
				t.Fatalf("%s failed unexpectedly: %+v", route, st)
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s timed out waiting for succeeded: %+v", route, st)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	// Verify all 4 routes are visible in Studio World MCP dashboard job list
	listReqID := uuid.Must(uuid.NewV7()).String()
	listReq := httptest.NewRequest(http.MethodPost, "/api/v1/world/job/list", bytes.NewBufferString(`{"project_id":"all","status":"all","route":"all","q":""}`))
	listReq.Header.Set("Authorization", "Bearer "+svcTok)
	listReq.Header.Set("Content-Type", "application/json")
	listReq.Header.Set("X-User-Id", userID)
	listReq.Header.Set("X-Organization-Id", orgID)
	listReq.Header.Set("X-Request-Id", listReqID)
	lw := httptest.NewRecorder()
	apiHandler.ServeHTTP(lw, listReq)
	if lw.Code != http.StatusOK {
		t.Fatalf("job/list failed: %d %s", lw.Code, lw.Body.String())
	}
	var listResp struct {
		Total int              `json:"total"`
		Items []map[string]any `json:"items"`
	}
	_ = json.Unmarshal(lw.Body.Bytes(), &listResp)
	if listResp.Total != 4 {
		t.Fatalf("expected 4 jobs visible on World MCP dashboard, got %d (%s)", listResp.Total, lw.Body.String())
	}

	// Verify world.job_result for route_d contains capture_audit with both train & held_out metrics
	rCode, rRes := callMCP("world.job_result", map[string]any{"job_id": jobIDs["route_d"]})
	if rCode != http.StatusOK {
		t.Fatalf("route_d job_result failed: %d %v", rCode, rRes)
	}
	resultObj, _ := rRes["result"].(map[string]any)
	auditObj, _ := resultObj["capture_audit"].(map[string]any)
	if auditObj == nil || auditObj["train_metrics"] == nil || auditObj["held_out_metrics"] == nil {
		t.Fatalf("route_d result missing capture_audit train_metrics/held_out_metrics: %+v", rRes)
	}

	// Verify shared PVC staging worked and cleaned up after completion
	if !strings.HasPrefix(seenSharedDir, "world-capture-inputs/") || !seenSharedFileExists {
		t.Fatalf("expected route_d shared PVC handoff, got dir=%q exists=%v", seenSharedDir, seenSharedFileExists)
	}
	if _, err := os.Stat(filepath.Join(sharedDir, jobIDs["route_d"])); !os.IsNotExist(err) {
		t.Fatalf("expected staged shared input dir to be cleaned up, stat err=%v", err)
	}

	// Verify zero K8s Deployment scaler calls & every operator acquired, warmed, reclaimed, released via control proxy
	if len(k8sScaler.calls) != 0 {
		t.Fatalf("expected 0 direct K8s scaler calls when control proxies are configured, got %v", k8sScaler.calls)
	}
	for appID, fwd := range map[string]*fakeEngineForwarder{
		"world-mirror":  fwdA,
		"world-3dgs":    fwdB,
		"world-dlss5":   fwdC,
		"world-capture": fwdD,
	} {
		if holdersAcquired[appID] != 1 || holdersReleased[appID] != 1 {
			t.Fatalf("%s lease lifecycle mismatch: acquired=%d released=%d", appID, holdersAcquired[appID], holdersReleased[appID])
		}
		if len(fwd.warmed) != 1 || len(fwd.reclaim) != 1 {
			t.Fatalf("%s operator-engine warm/reclaim mismatch: warmed=%d reclaim=%d", appID, len(fwd.warmed), len(fwd.reclaim))
		}
	}

	// Verify route_d rejects direct publish when mesh_draft is present
	pCode, _ := callMCP("world.publish", map[string]any{
		"job_id":               jobIDs["route_d"],
		"expected_revision_id": revID,
		"idempotency_key":      "pub-route-d-draft",
	})
	if pCode != http.StatusBadRequest {
		t.Fatalf("expected route_d publish with mesh_draft to be rejected with 400, got %d", pCode)
	}

	// Verify store migrationSQL includes route_d idempotent upgrade
	if !strings.Contains(migrationSQL, "'route_d'") || !strings.Contains(migrationSQL, "DROP CONSTRAINT") {
		t.Fatalf("expected migrationSQL to include idempotent route_d constraint upgrade")
	}
}
