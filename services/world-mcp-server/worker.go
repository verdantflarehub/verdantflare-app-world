package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

type GPUSchedulerLease struct {
	LeaseID      string `json:"lease_id"`
	FencingToken int64  `json:"fencing_token"`
	Version      int64  `json:"version"`
	State        string `json:"state"`
}

type GPUSchedulerClient struct {
	baseURL string
	token   string
	client  *http.Client
}

func NewGPUSchedulerClient(baseURL, token, caFile string) (*GPUSchedulerClient, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmed == "" {
		return nil, nil
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("invalid GPU_SCHEDULER_URL")
	}
	client, err := newHTTPClientWithCA(caFile, 30*time.Second)
	if err != nil {
		return nil, err
	}
	return &GPUSchedulerClient{baseURL: u.String(), token: strings.TrimSpace(token), client: client}, nil
}

func (c *GPUSchedulerClient) Acquire(ctx context.Context, jobID string, peakBudgetMiB int64, opts ...string) (GPUSchedulerLease, error) {
	if c == nil {
		return GPUSchedulerLease{LeaseID: "local-" + jobID, FencingToken: 1, Version: 1, State: "granted"}, nil
	}
	stageID := "route_a_worldmirror2"
	attemptID := "attempt-1"
	if len(opts) >= 1 && strings.TrimSpace(opts[0]) != "" {
		stageID = strings.TrimSpace(opts[0])
	}
	if len(opts) >= 2 && strings.TrimSpace(opts[1]) != "" {
		attemptID = strings.TrimSpace(opts[1])
	}
	body, _ := json.Marshal(map[string]any{
		"idempotency_key":      "world-mcp-acquire-" + jobID + "-" + attemptID,
		"holder_app_id":        "world-mcp",
		"consumer_kind":        "world_reconstruct",
		"task_id":              jobID,
		"attempt_id":           attemptID,
		"stage_id":             stageID,
		"card_count":           1,
		"k8s_slots_required":   1,
		"peak_budget_mib":      peakBudgetMiB,
		"startup_free_min_mib": peakBudgetMiB,
		"ttl_seconds":          600,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/internal/v1/gpu-scheduler/leases/acquire", bytes.NewReader(body))
	if err != nil {
		return GPUSchedulerLease{}, errDependency
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return GPUSchedulerLease{}, errDependency
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusAccepted {
		log.Printf("world-mcp gpu-scheduler acquire failed job=%s status=%d body=%s", jobID, resp.StatusCode, strings.TrimSpace(string(raw)))
		return GPUSchedulerLease{}, errDependency
	}
	var out GPUSchedulerLease
	if err := json.Unmarshal(raw, &out); err != nil || out.LeaseID == "" {
		log.Printf("world-mcp gpu-scheduler acquire invalid response job=%s body=%s", jobID, strings.TrimSpace(string(raw)))
		return GPUSchedulerLease{}, errDependency
	}
	return out, nil
}

func (c *GPUSchedulerClient) Release(ctx context.Context, lease GPUSchedulerLease, proof map[string]any, identity map[string]any, gpuEpoch int64) error {
	if c == nil || lease.LeaseID == "" {
		return nil
	}
	reclaimMode := "epoch_unload"
	if len(proof) == 0 {
		reclaimMode = "abort_unstarted"
	}
	payload := map[string]any{
		"idempotency_key":  "world-mcp-release-" + lease.LeaseID,
		"fencing_token":    lease.FencingToken,
		"expected_version": lease.Version,
		"worker_settled":   len(proof) > 0,
		"gpu_epoch":        gpuEpoch,
		"reclaim_mode":     reclaimMode,
	}
	if len(proof) > 0 {
		payload["reclaim_proof"] = proof
	}
	for _, k := range []string{"pod_uid", "container_id", "boot_id", "supervisor_pid", "supervisor_starttime_ticks"} {
		if v, ok := identity[k]; ok {
			payload[k] = v
		}
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/internal/v1/gpu-scheduler/leases/"+url.PathEscape(lease.LeaseID)+"/release", bytes.NewReader(body))
	if err != nil {
		return errDependency
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return errDependency
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		log.Printf("world-mcp gpu-scheduler release failed lease=%s status=%d body=%s", lease.LeaseID, resp.StatusCode, strings.TrimSpace(string(raw)))
		return errDependency
	}
	return nil
}

func (c *GPUSchedulerClient) Snapshot(ctx context.Context) map[string]any {
	if c == nil {
		return map[string]any{"configured": false}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/internal/v1/gpu-scheduler/snapshot", nil)
	if err != nil {
		return map[string]any{"configured": true, "reachable": false}
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return map[string]any{"configured": true, "reachable": false}
	}
	defer resp.Body.Close()
	var snap map[string]any
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&snap) != nil {
		return map[string]any{"configured": true, "reachable": false, "status": resp.StatusCode}
	}
	snap["configured"] = true
	snap["reachable"] = true
	return snap
}

type WorldMirrorDeliverable struct {
	Path   string `json:"path"`
	Role   string `json:"role"`
	Mime   string `json:"mime"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type WorldMirrorResponse struct {
	TaskID          string         `json:"task_id"`
	Status          string         `json:"status"`
	WorkerSettled   bool           `json:"worker_settled"`
	GPUEpoch        int64          `json:"gpu_epoch"`
	ReclaimProof    map[string]any `json:"reclaim_proof"`
	RuntimeIdentity map[string]any `json:"runtime_identity"`
	Result          struct {
		EngineVersion      string                   `json:"engine_version"`
		Purpose            string                   `json:"purpose"`
		ElapsedSec         float64                  `json:"elapsed_sec"`
		PeakVRAMMiB        float64                  `json:"peak_vram_mib"`
		SpzBytes           int64                    `json:"spz_bytes"`
		SpzSHA256          string                   `json:"spz_sha256"`
		ExportedGaussians  int64                    `json:"exported_gaussians"`
		OutputPreview      string                   `json:"output_preview"`
		MeanHeldOutPSNR    float64                  `json:"mean_held_out_psnr"`
		MaxEmptyPixelRatio float64                  `json:"max_empty_pixel_ratio"`
		CaptureAudit       map[string]any           `json:"capture_audit,omitempty"`
		Files              []WorldMirrorDeliverable `json:"files"`
	} `json:"result"`
}

// OperatorControlProxy combines lease proxying and operator-engine 0<->1 warm/reclaim
// through an operator control plane (world-mirror-control, world-3dgs-control,
// world-dlss5-control, world-capture-control) without direct K8s RBAC.
type OperatorControlProxy interface {
	StageLeaseClient
	StageEngineClient
}

type WorldMirrorClient interface {
	Health(ctx context.Context) (map[string]any, error)
	Reconstruct(ctx context.Context, lease GPUSchedulerLease, projectID, idempotencyKey string, images map[string]string) (WorldMirrorResponse, error)
	DownloadSPZ(ctx context.Context, taskID, projectID string) ([]byte, error)
}

// MultiRouteEngineClient extends WorldMirrorClient for Route B / Route C / Route D structured manifests and multi-file outputs.
type MultiRouteEngineClient interface {
	WorldMirrorClient
	ReconstructManifest(ctx context.Context, route string, lease GPUSchedulerLease, projectID, idempotencyKey string, sourceManifest map[string]any, inputFilesB64 map[string]string) (WorldMirrorResponse, error)
	DownloadFile(ctx context.Context, taskID, projectID, relPath string) ([]byte, error)
}

// SharedInputsEngineClient extends MultiRouteEngineClient with shared PVC directory handoff for large Route D frame bundles.
type SharedInputsEngineClient interface {
	MultiRouteEngineClient
	ReconstructManifestShared(ctx context.Context, route string, lease GPUSchedulerLease, projectID, idempotencyKey string, sourceManifest map[string]any, sharedInputsDir string, inputFilesB64 map[string]string) (WorldMirrorResponse, error)
}

type HTTPWorldMirrorClient struct {
	baseURL string
	client  *http.Client
}

func NewHTTPWorldMirrorClient(baseURL, caFile string) (*HTTPWorldMirrorClient, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmed == "" {
		return nil, nil
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("invalid WORLD_MIRROR_URL")
	}
	client, err := newHTTPClientWithCA(caFile, 45*time.Minute)
	if err != nil {
		return nil, err
	}
	return &HTTPWorldMirrorClient{baseURL: u.String(), client: client}, nil
}

func (c *HTTPWorldMirrorClient) Health(ctx context.Context) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/health", nil)
	if err != nil {
		return nil, errDependency
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, errDependency
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errDependency
	}
	var out map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return nil, errDependency
	}
	return out, nil
}

func (c *HTTPWorldMirrorClient) Reconstruct(ctx context.Context, lease GPUSchedulerLease, projectID, idempotencyKey string, images map[string]string) (WorldMirrorResponse, error) {
	payload, _ := json.Marshal(map[string]any{
		"project_id":       projectID,
		"idempotency_key":  idempotencyKey,
		"input_images_b64": images,
		"route":            "route_a_worldmirror2",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/reconstruct", bytes.NewReader(payload))
	if err != nil {
		return WorldMirrorResponse{}, errDependency
	}
	req.Header.Set("Content-Type", "application/json")
	if lease.LeaseID != "" {
		req.Header.Set("X-Vf-Gpu-Lease-Id", lease.LeaseID)
		req.Header.Set("X-Vf-Gpu-Fencing-Token", strconv.FormatInt(lease.FencingToken, 10))
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return WorldMirrorResponse{}, errDependency
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return WorldMirrorResponse{}, errDependency
	}
	var out WorldMirrorResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil || out.TaskID == "" {
		return WorldMirrorResponse{}, errDependency
	}
	return out, nil
}

func (c *HTTPWorldMirrorClient) ReconstructManifest(ctx context.Context, route string, lease GPUSchedulerLease, projectID, idempotencyKey string, sourceManifest map[string]any, inputFilesB64 map[string]string) (WorldMirrorResponse, error) {
	return c.ReconstructManifestShared(ctx, route, lease, projectID, idempotencyKey, sourceManifest, "", inputFilesB64)
}

func (c *HTTPWorldMirrorClient) ReconstructManifestShared(ctx context.Context, route string, lease GPUSchedulerLease, projectID, idempotencyKey string, sourceManifest map[string]any, sharedInputsDir string, inputFilesB64 map[string]string) (WorldMirrorResponse, error) {
	bodyMap := map[string]any{
		"project_id":      projectID,
		"idempotency_key": idempotencyKey,
		"route":           route,
		"source_manifest": sourceManifest,
	}
	if strings.TrimSpace(sharedInputsDir) != "" {
		bodyMap["shared_inputs_dir"] = strings.TrimSpace(sharedInputsDir)
	}
	if len(inputFilesB64) > 0 {
		bodyMap["input_files_b64"] = inputFilesB64
	}
	payload, _ := json.Marshal(bodyMap)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/reconstruct", bytes.NewReader(payload))
	if err != nil {
		return WorldMirrorResponse{}, errDependency
	}
	req.Header.Set("Content-Type", "application/json")
	if lease.LeaseID != "" {
		req.Header.Set("X-Vf-Gpu-Lease-Id", lease.LeaseID)
		req.Header.Set("X-Vf-Gpu-Fencing-Token", strconv.FormatInt(lease.FencingToken, 10))
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return WorldMirrorResponse{}, errDependency
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		log.Printf("world-mcp downstream /v1/reconstruct route=%s status=%d body=%s", route, resp.StatusCode, strings.TrimSpace(string(rawErr)))
		if resp.StatusCode == http.StatusUnprocessableEntity {
			return WorldMirrorResponse{}, errInvalid
		}
		return WorldMirrorResponse{}, errDependency
	}
	var out WorldMirrorResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out); err != nil || out.TaskID == "" {
		return WorldMirrorResponse{}, errDependency
	}
	return out, nil
}

func (c *HTTPWorldMirrorClient) DownloadFile(ctx context.Context, taskID, projectID, relPath string) ([]byte, error) {
	cleanRel := strings.TrimPrefix(path.Clean("/"+relPath), "/")
	if cleanRel == "" || strings.Contains(cleanRel, "..") {
		return nil, errInvalid
	}
	endpoint := fmt.Sprintf("%s/v1/tasks/%s/files/%s", c.baseURL, url.PathEscape(taskID), cleanRel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, errDependency
	}
	req.Header.Set("X-Project-Id", projectID)
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, errDependency
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errDependency
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, (128<<20)+1))
	if err != nil || int64(len(data)) > 128<<20 {
		return nil, errInvalid
	}
	return data, nil
}

func (c *HTTPWorldMirrorClient) DownloadSPZ(ctx context.Context, taskID, projectID string) ([]byte, error) {
	return c.DownloadFile(ctx, taskID, projectID, "scene.spz")
}

// verifySPZv2Bytes strictly checks gzip Niantic SPZ v2 header and complete 16 + N*(19+shDim) byte length.
func verifySPZv2Bytes(compressed []byte) bool {
	if len(compressed) == 0 || len(compressed) > (128<<20) {
		return false
	}
	zr, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return false
	}
	defer zr.Close()
	raw, err := io.ReadAll(io.LimitReader(zr, (512<<20)+1))
	if err != nil || len(raw) < 16 {
		return false
	}
	magic := binary.LittleEndian.Uint32(raw[0:4])
	ver := binary.LittleEndian.Uint32(raw[4:8])
	numPts := uint64(binary.LittleEndian.Uint32(raw[8:12]))
	shDeg := raw[12]
	if magic != 0x5053474E || ver != 2 || numPts == 0 {
		return false
	}
	var shDim uint64
	switch shDeg {
	case 0:
		shDim = 0
	case 1:
		shDim = 9
	case 2:
		shDim = 24
	case 3:
		shDim = 45
	default:
		return false
	}
	expected := 16 + numPts*(19+shDim)
	return uint64(len(raw)) == expected
}

// verifyGLBDualUVBytes parses glTF 2.0 binary JSON chunk to verify geometry, materials, UV0, and UV1.
func verifyGLBDualUVBytes(data []byte) (hasGeom, hasMat, hasUV0, hasUV1 bool) {
	if len(data) < 20 || string(data[0:4]) != "glTF" {
		return false, false, false, false
	}
	chunkLen := binary.LittleEndian.Uint32(data[12:16])
	if string(data[16:20]) != "JSON" || uint64(20)+uint64(chunkLen) > uint64(len(data)) {
		return false, false, false, false
	}
	var doc struct {
		Materials []any `json:"materials"`
		Meshes    []struct {
			Primitives []struct {
				Attributes map[string]any `json:"attributes"`
			} `json:"primitives"`
		} `json:"meshes"`
	}
	if json.Unmarshal(data[20:20+chunkLen], &doc) != nil {
		return false, false, false, false
	}
	hasMat = len(doc.Materials) > 0
	for _, m := range doc.Meshes {
		for _, p := range m.Primitives {
			hasGeom = true
			if _, ok := p.Attributes["TEXCOORD_0"]; ok {
				hasUV0 = true
			}
			if _, ok := p.Attributes["TEXCOORD_1"]; ok {
				hasUV1 = true
			}
		}
	}
	return hasGeom, hasMat, hasUV0, hasUV1
}

type WorldMirrorScaler interface {
	Scale(ctx context.Context, replicas int) error
}

type K8sDeploymentScaler struct {
	endpoint   string
	namespace  string
	deployment string
	tokenPath  string
	client     *http.Client
}

func NewK8sDeploymentScaler(namespace, deployment string) *K8sDeploymentScaler {
	host := strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_HOST"))
	port := strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_PORT"))
	if host == "" || port == "" {
		return nil
	}
	const saDir = "/var/run/secrets/kubernetes.io/serviceaccount"
	tokenPath := saDir + "/token"
	caPath := saDir + "/ca.crt"
	if _, err := os.Stat(tokenPath); err != nil {
		return nil
	}
	cli, err := newHTTPClientWithCA(caPath, 15*time.Second)
	if err != nil {
		return nil
	}
	if namespace == "" {
		if b, err := os.ReadFile(saDir + "/namespace"); err == nil && strings.TrimSpace(string(b)) != "" {
			namespace = strings.TrimSpace(string(b))
		} else {
			namespace = "verdantflare-app"
		}
	}
	return &K8sDeploymentScaler{
		endpoint:   fmt.Sprintf("https://%s:%s", host, port),
		namespace:  namespace,
		deployment: deployment,
		tokenPath:  tokenPath,
		client:     cli,
	}
}

func (s *K8sDeploymentScaler) Scale(ctx context.Context, replicas int) error {
	if s == nil {
		return nil
	}
	tokBytes, err := os.ReadFile(s.tokenPath)
	if err != nil {
		return errDependency
	}
	body := fmt.Sprintf(`{"spec":{"replicas":%d}}`, replicas)
	ep := fmt.Sprintf("%s/apis/apps/v1/namespaces/%s/deployments/%s/scale", s.endpoint, url.PathEscape(s.namespace), url.PathEscape(s.deployment))
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, ep, strings.NewReader(body))
	if err != nil {
		return errDependency
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tokBytes)))
	req.Header.Set("Content-Type", "application/merge-patch+json")
	resp, err := s.client.Do(req)
	if err != nil {
		return errDependency
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		log.Printf("world-mcp scale %s/%s replicas=%d failed status=%d body=%s", s.namespace, s.deployment, replicas, resp.StatusCode, strings.TrimSpace(string(raw)))
		return errDependency
	}
	log.Printf("world-mcp scale %s/%s replicas=%d ok", s.namespace, s.deployment, replicas)
	return nil
}

type Worker struct {
	store              JobStore
	projects           ProjectClient
	artifacts          ArtifactClient
	scheduler          *GPUSchedulerClient
	mirror             WorldMirrorClient
	scaler             WorldMirrorScaler
	cycles             WorldMirrorClient
	cyclesScaler       WorldMirrorScaler
	dlss               WorldMirrorClient
	dlssScaler         WorldMirrorScaler
	capture            WorldMirrorClient
	captureScaler      WorldMirrorScaler
	controls           map[string]OperatorControlProxy
	sharedWorkspaceDir string
}

func probeModelStatus(ctx context.Context, appID, route, engine string, client WorldMirrorClient) map[string]any {
	st := map[string]any{
		"app_id":  appID,
		"route":   route,
		"engine":  engine,
		"owner":   "world-mcp",
		"state":   "not_configured",
		"healthy": false,
	}
	if client == nil {
		return st
	}
	st["state"] = "scaled_to_zero"
	if health, err := client.Health(ctx); err == nil {
		st["state"] = "ready"
		st["healthy"] = true
		st["health"] = health
	}
	return st
}

func (w *Worker) ModelsStatus(ctx context.Context) map[string]any {
	var mirrorClient, cyclesClient, dlssClient, captureClient WorldMirrorClient
	if w != nil {
		mirrorClient = w.mirror
		cyclesClient = w.cycles
		dlssClient = w.dlss
		captureClient = w.capture
	}
	models := []map[string]any{
		probeModelStatus(ctx, "world-mirror", "route_a", "HY-WorldMirror-2.0", mirrorClient),
		probeModelStatus(ctx, "world-3dgs", "route_b", "Cycles + 3DGS", cyclesClient),
		probeModelStatus(ctx, "world-dlss5", "route_c", "DLSS 5 Sim2Real", dlssClient),
		probeModelStatus(ctx, "world-capture", "route_d", "Real-Capture 3DGS (Experimental)", captureClient),
	}
	var gpu map[string]any
	if w != nil && w.scheduler != nil {
		gpu = w.scheduler.Snapshot(ctx)
	} else {
		gpu = map[string]any{"configured": false}
	}
	return map[string]any{
		"models": models,
		"gpu":    gpu,
	}
}

// ExecuteJob runs one Route A / Route B / Route C / Route D reconstruction job using the
// frozen authority and write_id persisted on the JobRecord (design section 7.1).
func (w *Worker) ExecuteJob(ctx context.Context, job JobRecord) error {
	if w == nil || w.projects == nil || w.artifacts == nil || w.store == nil {
		return errDependency
	}
	var engineClient WorldMirrorClient
	var engineScaler WorldMirrorScaler
	var routeTag string
	switch job.Route {
	case "route_a":
		engineClient, engineScaler, routeTag = w.mirror, w.scaler, "world_mirror"
	case "route_b":
		engineClient, engineScaler, routeTag = w.cycles, w.cyclesScaler, "world_3dgs"
	case "route_c":
		engineClient, engineScaler, routeTag = w.dlss, w.dlssScaler, "world_dlss5"
	case "route_d":
		engineClient, engineScaler, routeTag = w.capture, w.captureScaler, "world_capture"
	default:
		_ = w.store.UpdateState(ctx, job.JobID, "failed", "unsupported_route", "", nil)
		return errInvalid
	}
	if engineClient == nil {
		_ = w.store.UpdateState(ctx, job.JobID, "failed", routeTag+"_not_configured", "", nil)
		return errDependency
	}
	var routeCtrl OperatorControlProxy
	if w.controls != nil {
		routeCtrl = w.controls[job.Route]
		if routeCtrl == nil {
			_ = w.store.UpdateState(ctx, job.JobID, "failed", "control_unavailable", "", nil)
			return errDependency
		}
	}

	auth := Authority{
		UserID:         job.AuthorityUserID,
		OrganizationID: job.OrganizationID,
		RequestID:      uuid.Must(uuid.NewV7()).String(),
	}
	_ = w.store.UpdateState(ctx, job.JobID, "acquiring", "loading_inputs", "", nil)
	proj, err := w.projects.Open(ctx, auth, job.ProjectID, job.PriorRevisionID, false)
	if err != nil {
		log.Printf("world-mcp worker job=%s stage=project_open_failed err=%v", job.JobID, err)
		_ = w.store.UpdateState(ctx, job.JobID, "failed", "project_open_failed", "", nil)
		return err
	}
	fileVer := map[string]struct {
		Path string
		Ref  ContentRef
	}{}
	for _, f := range proj.Manifest.Files {
		fileVer[f.FileID] = struct {
			Path string
			Ref  ContentRef
		}{Path: f.Path, Ref: f.ContentRef}
	}

	useSharedDir := job.Route == "route_d" && strings.TrimSpace(w.sharedWorkspaceDir) != ""
	var stagedJobDir string
	var sharedRelDir string
	var sharedSourceManifest map[string]any
	if useSharedDir {
		stagedJobDir = filepath.Join(strings.TrimSpace(w.sharedWorkspaceDir), job.JobID)
		if mkErr := os.MkdirAll(stagedJobDir, 0o755); mkErr != nil {
			log.Printf("world-mcp worker job=%s stage=shared_dir_mkdir_failed err=%v", job.JobID, mkErr)
			_ = w.store.UpdateState(ctx, job.JobID, "failed", "input_stage_failed", "", nil)
			return errDependency
		}
		defer func() { _ = os.RemoveAll(stagedJobDir) }()
		sharedRelDir = path.Join("world-capture-inputs", job.JobID)
	}

	images := make(map[string]string, len(job.InputFileIDs))
	for i, fid := range job.InputFileIDs {
		entry, ok := fileVer[fid]
		if !ok || !entry.Ref.Valid() {
			log.Printf("world-mcp worker job=%s stage=input_missing file_id=%s", job.JobID, fid)
			_ = w.store.UpdateState(ctx, job.JobID, "failed", "input_missing", "", nil)
			return errNotFound
		}
		var name string
		if job.Route == "route_a" {
			name = path.Base(entry.Path)
		} else {
			name = strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(entry.Path, "\\", "/")), "/")
		}
		if name == "" || name == "." || name == "/" || strings.Contains(name, "..") {
			name = fmt.Sprintf("input_%02d.png", i)
		}
		var buf bytes.Buffer
		if _, err := w.artifacts.DownloadContent(ctx, auth, entry.Ref, job.ProjectID, job.PriorRevisionID, &buf, 32<<20); err != nil {
			log.Printf("world-mcp worker job=%s stage=input_download_failed file_id=%s err=%v", job.JobID, fid, err)
			_ = w.store.UpdateState(ctx, job.JobID, "failed", "input_download_failed", "", nil)
			return err
		}
		if useSharedDir {
			if strings.HasSuffix(strings.ToLower(name), "manifest.json") {
				_ = json.Unmarshal(buf.Bytes(), &sharedSourceManifest)
				continue
			}
			dst := filepath.Join(stagedJobDir, filepath.FromSlash(name))
			if mkErr := os.MkdirAll(filepath.Dir(dst), 0o755); mkErr != nil {
				_ = w.store.UpdateState(ctx, job.JobID, "failed", "input_stage_failed", "", nil)
				return errDependency
			}
			if wErr := os.WriteFile(dst, buf.Bytes(), 0o644); wErr != nil {
				_ = w.store.UpdateState(ctx, job.JobID, "failed", "input_stage_failed", "", nil)
				return errDependency
			}
			continue
		}
		images[name] = base64.StdEncoding.EncodeToString(buf.Bytes())
	}

	var budgetMiB int64 = 10240
	switch job.Route {
	case "route_b":
		budgetMiB = 16384
	case "route_c":
		budgetMiB = 8192
	case "route_d":
		budgetMiB = 10240
	}
	attemptNum := job.Attempt
	if attemptNum <= 0 {
		attemptNum = 1
	}

	var lease GPUSchedulerLease
	var ctrlMu sync.Mutex
	var ctrlDecision StageLeaseDecision
	var ctrlRunNonce string
	var ctrlWarmed bool
	var ctrlBoundPodUID, ctrlBoundContainerID, ctrlBoundBootID string
	var hbCancel context.CancelFunc
	var hbDone chan struct{}
	var settledOnce sync.Once
	var cleanupFailed bool
	runCtx, stopRun := context.WithCancel(ctx)
	defer stopRun()

	stopHeartbeat := func() {
		if hbCancel != nil {
			hbCancel()
		}
		if hbDone != nil {
			<-hbDone
			hbDone = nil
		}
	}

	settleGPU := func(proof map[string]any, identity map[string]any, gpuEpoch int64) {
		settledOnce.Do(func() {
			stopHeartbeat()
			if routeCtrl != nil {
				bgCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()
				ctrlMu.Lock()
				dec := ctrlDecision
				warmed := ctrlWarmed
				runNonce := ctrlRunNonce
				podUID, contID, bootID := ctrlBoundPodUID, ctrlBoundContainerID, ctrlBoundBootID
				ctrlMu.Unlock()
				if dec.LeaseID == "" {
					return
				}
				reclaimMode := "abort_unstarted"
				workerSettled := false
				if warmed {
					recRes, rErr := routeCtrl.Reclaim(bgCtx, dec.LeaseID)
					for retry := 0; retry < 25 && bgCtx.Err() == nil && (rErr != nil || !recRes.ScaledToZero || !recRes.WorkerSettled); retry++ {
						time.Sleep(2 * time.Second)
						recRes, rErr = routeCtrl.Reclaim(bgCtx, dec.LeaseID)
					}
					cleanupFailed = rErr != nil || !recRes.ScaledToZero || !recRes.WorkerSettled
					if rErr != nil {
						log.Printf("world-mcp worker job=%s stage=control_reclaim_warning lease=%s err=%v", job.JobID, dec.LeaseID, rErr)
					}
					if rErr == nil && recRes.ScaledToZero && recRes.WorkerSettled {
						reclaimMode = "container_exited"
						workerSettled = true
					} else if len(proof) > 0 {
						reclaimMode = "epoch_unload"
						workerSettled = true
					} else {
						reclaimMode = "container_exited"
						workerSettled = false
					}
				}
				if podUID == "" && identity != nil {
					podUID, _ = identity["pod_uid"].(string)
					contID, _ = identity["container_id"].(string)
					bootID, _ = identity["boot_id"].(string)
				}
				relReq := StageReleaseRequest{
					IdempotencyKey:  "world-mcp-release-" + dec.LeaseID,
					FencingToken:    dec.FencingToken,
					ExpectedVersion: dec.Version,
					WorkerSettled:   workerSettled,
					PodUID:          podUID,
					ContainerID:     contID,
					BootID:          bootID,
					ReclaimMode:     reclaimMode,
					RunNonce:        runNonce,
				}
				if reclaimMode == "container_exited" && workerSettled && podUID != "" {
					relReq.ReclaimProof = map[string]any{"mode": "container_exited", "pod_uid": podUID, "container_id": contID, "boot_id": bootID, "gpu_uuids": dec.GPUUUIDs, "scaled_to_zero": true, "worker_settled": true, "desired_replicas": 0, "ready_replicas": 0}
				}
				if reclaimMode == "epoch_unload" && len(proof) > 0 {
					relReq.ReclaimProof = proof
				}
				releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer releaseCancel()
				for attempt := 0; attempt < 15 && releaseCtx.Err() == nil; attempt++ {
					if attempt > 0 {
						time.Sleep(2 * time.Second)
					}
					released, relErr := routeCtrl.Release(releaseCtx, dec.LeaseID, relReq)
					if relErr == nil && released.Terminal() {
						return
					}
					latest, gErr := routeCtrl.Get(releaseCtx, dec.LeaseID)
					if gErr == nil {
						if latest.Terminal() {
							return
						}
						if latest.FencingToken != dec.FencingToken {
							break
						}
						if latest.Version > relReq.ExpectedVersion {
							relReq.ExpectedVersion = latest.Version
							relReq.IdempotencyKey = fmt.Sprintf("world-mcp-release-%s-v%d", dec.LeaseID, latest.Version)
						}
					}
				}
				cleanupFailed = true
				log.Printf("world-mcp worker job=%s stage=control_release_unconfirmed lease=%s", job.JobID, dec.LeaseID)
				return
			}
			if engineScaler != nil {
				downCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				_ = engineScaler.Scale(downCtx, 0)
			}
			_ = w.scheduler.Release(context.Background(), lease, proof, identity, gpuEpoch)
		})
	}

	if routeCtrl != nil {
		ctrlRunNonce = uuid.Must(uuid.NewV7()).String()
		acqReq := StageAcquireRequest{
			IdempotencyKey:   fmt.Sprintf("world-mcp-acquire-%s-attempt-%d", job.JobID, attemptNum),
			ConsumerKind:     "world_reconstruct",
			TaskID:           job.JobID,
			AttemptID:        fmt.Sprintf("attempt-%d", attemptNum),
			StageID:          job.Route,
			CardCount:        1,
			K8sSlotsRequired: 1,
			PeakBudgetMiB:    budgetMiB,
			StartupFreeMiB:   budgetMiB,
			PriorityClass:    "shared_slice",
			TTLSeconds:       600,
			RunNonce:         ctrlRunNonce,
		}
		dec, status, acqErr := routeCtrl.Acquire(ctx, acqReq)
		if acqErr != nil {
			log.Printf("world-mcp worker job=%s stage=gpu_lease_failed err=%v", job.JobID, acqErr)
			_ = w.store.UpdateState(ctx, job.JobID, "failed", "gpu_lease_failed", "", nil)
			return acqErr
		}
		ctrlMu.Lock()
		ctrlDecision = dec
		ctrlMu.Unlock()
		if status == http.StatusAccepted || !dec.Granted() {
			_ = w.store.UpdateState(ctx, job.JobID, "acquiring", "waiting_gpu_lease", dec.LeaseID, nil)
			waitDeadline := time.Now().Add(15 * time.Minute)
			for !dec.Granted() && time.Now().Before(waitDeadline) {
				if dec.Terminal() {
					_ = w.store.UpdateState(ctx, job.JobID, "failed", "gpu_lease_expired", dec.LeaseID, nil)
					return errDependency
				}
				select {
				case <-ctx.Done():
					settleGPU(nil, nil, 0)
					_ = w.store.UpdateState(context.Background(), job.JobID, "cancelled", "gpu_lease_cancelled", dec.LeaseID, nil)
					return ctx.Err()
				case <-time.After(3 * time.Second):
					if cur, gErr := w.store.Get(context.Background(), job.OrganizationID, job.JobID); gErr == nil && cur.State == "cancelling" {
						settleGPU(nil, nil, 0)
						_ = w.store.UpdateState(context.Background(), job.JobID, "cancelled", "cancelled_settled", dec.LeaseID, nil)
						return nil
					}
					nextDec, gErr := routeCtrl.Get(ctx, dec.LeaseID)
					if gErr == nil {
						dec = nextDec
						ctrlMu.Lock()
						ctrlDecision = dec
						ctrlMu.Unlock()
					}
				}
			}
			if !dec.Granted() {
				settleGPU(nil, nil, 0)
				_ = w.store.UpdateState(ctx, job.JobID, "failed", "gpu_lease_timeout", dec.LeaseID, nil)
				return errDependency
			}
		}
		lease = GPUSchedulerLease{
			LeaseID:      dec.LeaseID,
			FencingToken: dec.FencingToken,
			Version:      dec.Version,
			State:        dec.State,
		}
		_ = w.store.UpdateState(ctx, job.JobID, "acquiring", "waking_"+routeTag, lease.LeaseID, nil)
		ctrlWarmed = true // A lost response can follow a successful scale-up.
		if wErr := routeCtrl.Warm(ctx, lease.LeaseID); wErr != nil {
			log.Printf("world-mcp worker job=%s stage=%s_warm_failed err=%v", job.JobID, routeTag, wErr)
			settleGPU(nil, nil, 0)
			_ = w.store.UpdateState(ctx, job.JobID, "failed", routeTag+"_scale_failed", lease.LeaseID, nil)
			return wErr
		}

		var healthInfo map[string]any
		ready := false
		deadline := time.Now().Add(5 * time.Minute)
		lastHB := time.Now()
		for time.Now().Before(deadline) {
			if h, hErr := engineClient.Health(ctx); hErr == nil {
				healthInfo = h
				ready = true
				break
			}
			if time.Since(lastHB) >= 60*time.Second {
				ctrlMu.Lock()
				curDec := ctrlDecision
				ctrlMu.Unlock()
				if hbDec, hbErr := routeCtrl.Heartbeat(ctx, curDec.LeaseID, StageHeartbeatRequest{
					IdempotencyKey:  "world-mcp-hb-wake-" + uuid.Must(uuid.NewV7()).String(),
					FencingToken:    curDec.FencingToken,
					ExpectedVersion: curDec.Version,
					TTLSeconds:      600,
					RunNonce:        ctrlRunNonce,
				}); hbErr == nil && hbDec.Granted() && hbDec.LeaseID == curDec.LeaseID && hbDec.Version > 0 {
					ctrlMu.Lock()
					ctrlDecision = hbDec
					ctrlMu.Unlock()
				} else {
					settleGPU(nil, nil, 0)
					_ = w.store.UpdateState(context.Background(), job.JobID, "failed", "heartbeat_failed", lease.LeaseID, nil)
					return errDependency
				}
				lastHB = time.Now()
			}
			select {
			case <-ctx.Done():
				settleGPU(nil, nil, 0)
				_ = w.store.UpdateState(context.Background(), job.JobID, "cancelled", routeTag+"_wake_cancelled", lease.LeaseID, nil)
				return ctx.Err()
			case <-time.After(3 * time.Second):
				if cur, gErr := w.store.Get(context.Background(), job.OrganizationID, job.JobID); gErr == nil && cur.State == "cancelling" {
					settleGPU(nil, nil, 0)
					_ = w.store.UpdateState(context.Background(), job.JobID, "cancelled", "cancelled_settled", lease.LeaseID, nil)
					return nil
				}
			}
		}
		if !ready {
			settleGPU(nil, nil, 0)
			_ = w.store.UpdateState(ctx, job.JobID, "failed", routeTag+"_wake_timeout", lease.LeaseID, nil)
			return errDependency
		}
		if rtIdent, ok := healthInfo["runtime_identity"].(map[string]any); ok {
			pUID, _ := rtIdent["pod_uid"].(string)
			cID, _ := rtIdent["container_id"].(string)
			bID, _ := rtIdent["boot_id"].(string)
			if pUID != "" && cID != "" && bID != "" && len(dec.GPUUUIDs) > 0 {
				ctrlMu.Lock()
				curDec := ctrlDecision
				ctrlMu.Unlock()
				bindDec, bErr := routeCtrl.BindTarget(ctx, curDec.LeaseID, StageBindRequest{
					IdempotencyKey:  "world-mcp-bind-" + job.JobID + "-" + fmt.Sprintf("%d", attemptNum),
					FencingToken:    curDec.FencingToken,
					ExpectedVersion: curDec.Version,
					TTLSeconds:      600,
					NodeUID:         curDec.NodeUID,
					PodUID:          pUID,
					ContainerID:     cID,
					BootID:          bID,
					ActualGPUUUIDs:  curDec.GPUUUIDs,
					RunNonce:        ctrlRunNonce,
				})
				if bErr == nil && bindDec.Granted() && bindDec.LeaseID == curDec.LeaseID && bindDec.Version > 0 {
					ctrlMu.Lock()
					ctrlDecision = bindDec
					ctrlBoundPodUID, ctrlBoundContainerID, ctrlBoundBootID = pUID, cID, bID
					ctrlMu.Unlock()
					lease.Version = bindDec.Version
				} else if bErr != nil {
					log.Printf("world-mcp worker job=%s stage=bind_target_warning lease=%s err=%v", job.JobID, curDec.LeaseID, bErr)
				}
			}
		}
		if ctrlBoundPodUID == "" {
			settleGPU(nil, nil, 0)
			_ = w.store.UpdateState(context.Background(), job.JobID, "failed", "bind_target_failed", lease.LeaseID, nil)
			return errDependency
		}
		// Keep lease alive during long Route B / Route D training runs (up to 45m).
		var hbCtx context.Context
		hbCtx, hbCancel = context.WithCancel(ctx)
		defer hbCancel()
		hbDone = make(chan struct{})
		go func() {
			defer close(hbDone)
			ticker := time.NewTicker(60 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-hbCtx.Done():
					return
				case <-ticker.C:
					ctrlMu.Lock()
					curDec := ctrlDecision
					pUID, cID, bID := ctrlBoundPodUID, ctrlBoundContainerID, ctrlBoundBootID
					ctrlMu.Unlock()
					hbDec, hbErr := routeCtrl.Heartbeat(hbCtx, curDec.LeaseID, StageHeartbeatRequest{
						IdempotencyKey:  "world-mcp-hb-" + uuid.Must(uuid.NewV7()).String(),
						FencingToken:    curDec.FencingToken,
						ExpectedVersion: curDec.Version,
						TTLSeconds:      600,
						PodUID:          pUID,
						ContainerID:     cID,
						BootID:          bID,
						RunNonce:        ctrlRunNonce,
					})
					if hbErr == nil && hbDec.Granted() && hbDec.LeaseID == curDec.LeaseID && hbDec.Version > 0 {
						ctrlMu.Lock()
						ctrlDecision = hbDec
						ctrlMu.Unlock()
					} else {
						stopRun()
						return
					}
				}
			}
		}()
	} else {
		lease, err = w.scheduler.Acquire(ctx, job.JobID, budgetMiB, job.Route, fmt.Sprintf("attempt-%d", attemptNum))
		if err != nil {
			log.Printf("world-mcp worker job=%s stage=gpu_lease_failed err=%v", job.JobID, err)
			_ = w.store.UpdateState(ctx, job.JobID, "failed", "gpu_lease_failed", "", nil)
			return err
		}
		if engineScaler != nil {
			_ = w.store.UpdateState(ctx, job.JobID, "acquiring", "waking_"+routeTag, lease.LeaseID, nil)
			if err := engineScaler.Scale(ctx, 1); err != nil {
				settleGPU(nil, nil, 0)
				_ = w.store.UpdateState(ctx, job.JobID, "failed", routeTag+"_scale_failed", lease.LeaseID, nil)
				return err
			}
			ready := false
			deadline := time.Now().Add(3 * time.Minute)
			for time.Now().Before(deadline) {
				if _, hErr := engineClient.Health(ctx); hErr == nil {
					ready = true
					break
				}
				select {
				case <-ctx.Done():
					settleGPU(nil, nil, 0)
					_ = w.store.UpdateState(context.Background(), job.JobID, "cancelled", routeTag+"_wake_cancelled", lease.LeaseID, nil)
					return ctx.Err()
				case <-time.After(3 * time.Second):
					if cur, gErr := w.store.Get(context.Background(), job.OrganizationID, job.JobID); gErr == nil && cur.State == "cancelling" {
						settleGPU(nil, nil, 0)
						_ = w.store.UpdateState(context.Background(), job.JobID, "cancelled", "cancelled_settled", lease.LeaseID, nil)
						return nil
					}
				}
			}
			if !ready {
				settleGPU(nil, nil, 0)
				_ = w.store.UpdateState(ctx, job.JobID, "failed", routeTag+"_wake_timeout", lease.LeaseID, nil)
				return errDependency
			}
		}
	}
	_ = w.store.UpdateState(ctx, job.JobID, "running", routeTag+"_infer", lease.LeaseID, nil)

	var resp WorldMirrorResponse
	if job.Route == "route_a" {
		resp, err = engineClient.Reconstruct(runCtx, lease, job.ProjectID, job.IdempotencyKey, images)
	} else {
		mc, ok := engineClient.(MultiRouteEngineClient)
		if !ok {
			settleGPU(nil, nil, 0)
			_ = w.store.UpdateState(runCtx, job.JobID, "failed", routeTag+"_client_unsupported", lease.LeaseID, nil)
			return errDependency
		}
		if useSharedDir {
			if sc, okShared := engineClient.(SharedInputsEngineClient); okShared {
				resp, err = sc.ReconstructManifestShared(runCtx, job.Route, lease, job.ProjectID, job.IdempotencyKey, sharedSourceManifest, sharedRelDir, nil)
			} else {
				resp, err = mc.ReconstructManifest(runCtx, job.Route, lease, job.ProjectID, job.IdempotencyKey, sharedSourceManifest, nil)
			}
		} else {
			var sourceManifest map[string]any
			inputFiles := make(map[string]string, len(images))
			for k, b64v := range images {
				if strings.HasSuffix(strings.ToLower(k), "manifest.json") {
					if raw, decErr := base64.StdEncoding.DecodeString(b64v); decErr == nil {
						_ = json.Unmarshal(raw, &sourceManifest)
					}
					continue
				}
				inputFiles[k] = b64v
			}
			resp, err = mc.ReconstructManifest(runCtx, job.Route, lease, job.ProjectID, job.IdempotencyKey, sourceManifest, inputFiles)
		}
	}
	if runCtx.Err() != nil && err == nil {
		err = runCtx.Err()
	}
	if err != nil {
		log.Printf("world-mcp worker job=%s stage=%s_failed err=%v", job.JobID, routeTag, err)
		settleGPU(nil, nil, 0)
		if cur, gErr := w.store.Get(context.Background(), job.OrganizationID, job.JobID); gErr == nil && cur.State == "cancelling" {
			_ = w.store.UpdateState(context.Background(), job.JobID, "cancelled", "cancelled_settled", lease.LeaseID, nil)
			return nil
		}
		failStage := routeTag + "_failed"
		if errors.Is(err, errInvalid) {
			failStage = routeTag + "_rejected_422"
		}
		_ = w.store.UpdateState(ctx, job.JobID, "failed", failStage, lease.LeaseID, nil)
		return err
	}
	if cur, gErr := w.store.Get(context.Background(), job.OrganizationID, job.JobID); gErr == nil && cur.State == "cancelling" {
		settleGPU(resp.ReclaimProof, resp.RuntimeIdentity, resp.GPUEpoch)
		_ = w.store.UpdateState(context.Background(), job.JobID, "cancelled", "cancelled_settled", lease.LeaseID, nil)
		return nil
	}

	// Download all declared deliverables BEFORE scaling down the ephemeral GPU pod
	type downloadedArtifact struct {
		RelPath string
		Role    string
		Mime    string
		Bytes   []byte
		SHA256  string
	}
	var downloaded []downloadedArtifact
	if len(resp.Result.Files) > 0 {
		mc, ok := engineClient.(MultiRouteEngineClient)
		if !ok {
			settleGPU(resp.ReclaimProof, resp.RuntimeIdentity, resp.GPUEpoch)
			_ = w.store.UpdateState(ctx, job.JobID, "failed", "download_client_unsupported", lease.LeaseID, nil)
			return errDependency
		}
		for _, df := range resp.Result.Files {
			b, dErr := mc.DownloadFile(ctx, resp.TaskID, job.ProjectID, df.Path)
			if dErr != nil || len(b) == 0 {
				settleGPU(resp.ReclaimProof, resp.RuntimeIdentity, resp.GPUEpoch)
				_ = w.store.UpdateState(ctx, job.JobID, "failed", "deliverable_download_failed", lease.LeaseID, nil)
				return errDependency
			}
			sum := sha256.Sum256(b)
			actSHA := hex.EncodeToString(sum[:])
			if df.SHA256 != "" && df.SHA256 != actSHA {
				settleGPU(resp.ReclaimProof, resp.RuntimeIdentity, resp.GPUEpoch)
				_ = w.store.UpdateState(ctx, job.JobID, "failed", "deliverable_sha_mismatch", lease.LeaseID, nil)
				return errInvalid
			}
			mimeType := df.Mime
			if mimeType == "" {
				mimeType = "application/octet-stream"
			}
			downloaded = append(downloaded, downloadedArtifact{RelPath: df.Path, Role: df.Role, Mime: mimeType, Bytes: b, SHA256: actSHA})
		}
	} else {
		spzBytes, dErr := engineClient.DownloadSPZ(ctx, resp.TaskID, job.ProjectID)
		if dErr != nil || len(spzBytes) == 0 {
			settleGPU(resp.ReclaimProof, resp.RuntimeIdentity, resp.GPUEpoch)
			_ = w.store.UpdateState(ctx, job.JobID, "failed", "spz_download_failed", lease.LeaseID, nil)
			return errDependency
		}
		sum := sha256.Sum256(spzBytes)
		actSHA := hex.EncodeToString(sum[:])
		if resp.Result.SpzSHA256 != "" && resp.Result.SpzSHA256 != actSHA {
			settleGPU(resp.ReclaimProof, resp.RuntimeIdentity, resp.GPUEpoch)
			_ = w.store.UpdateState(ctx, job.JobID, "failed", "spz_sha_mismatch", lease.LeaseID, nil)
			return errInvalid
		}
		downloaded = append(downloaded, downloadedArtifact{RelPath: "scene.spz", Role: "world_splat", Mime: "application/octet-stream", Bytes: spzBytes, SHA256: actSHA})
	}

	// Scale down pod BEFORE releasing GPU lease to avoid race condition
	settleGPU(resp.ReclaimProof, resp.RuntimeIdentity, resp.GPUEpoch)
	if cleanupFailed || runCtx.Err() != nil {
		_ = w.store.UpdateState(context.Background(), job.JobID, "failed", "lease_settlement_failed", lease.LeaseID, nil)
		return errDependency
	}

	_ = w.store.UpdateState(ctx, job.JobID, "validating", "uploading_artifact", lease.LeaseID, nil)

	// Real byte-level audit (never hardcoded true)
	spzDecodable := false
	glbGeom, glbMat, hasUV0, hasUV1 := false, false, false, false
	uploadedFiles := make([]map[string]any, 0, len(downloaded))
	var primaryReceipt ArtifactUploadReceipt
	var primaryPath string
	hasPrimarySPZ := false
	baseWriteID := job.WriteID
	if !validUUID(baseWriteID) {
		baseWriteID = uuid.Must(uuid.NewV7()).String()
	}
	for idx, item := range downloaded {
		lower := strings.ToLower(item.RelPath)
		if strings.HasSuffix(lower, ".spz") {
			spzDecodable = verifySPZv2Bytes(item.Bytes)
		} else if strings.HasSuffix(lower, ".glb") {
			glbGeom, glbMat, hasUV0, hasUV1 = verifyGLBDualUVBytes(item.Bytes)
		}
		wID := baseWriteID
		if idx > 0 {
			wID = uuid.Must(uuid.NewV7()).String()
		}
		rec, uErr := w.artifacts.UploadImmutable(ctx, auth, wID, job.ProjectID, item.Mime, item.Bytes)
		if uErr != nil {
			log.Printf("world-mcp worker job=%s stage=artifact_upload_failed file=%s err=%v", job.JobID, item.RelPath, uErr)
			_ = w.store.UpdateState(ctx, job.JobID, "failed", "artifact_upload_failed", lease.LeaseID, nil)
			return uErr
		}
		destPath := fmt.Sprintf("world/reconstruct/%s/%s", job.JobID, strings.TrimPrefix(path.Clean("/"+item.RelPath), "/"))
		if idx == 0 || (!hasPrimarySPZ && strings.HasSuffix(lower, ".spz")) {
			primaryReceipt = rec
			primaryPath = destPath
			if strings.HasSuffix(lower, ".spz") {
				hasPrimarySPZ = true
			}
		}
		uploadedFiles = append(uploadedFiles, map[string]any{
			"path": destPath,
			"role": item.Role,
			"content_ref": map[string]any{
				"store_id":    rec.StoreID,
				"artifact_id": rec.ArtifactID,
				"version_id":  rec.VersionID,
			},
			"size":   rec.SizeBytes,
			"sha256": rec.SHA256,
		})
	}

	minPSNR := 26.0
	if rawFloor := strings.TrimSpace(os.Getenv("WORLD_3DGS_MIN_PSNR")); rawFloor != "" {
		if parsed, pErr := strconv.ParseFloat(rawFloor, 64); pErr == nil && parsed > 0 {
			minPSNR = parsed
		}
	}
	camRegOK := job.Route == "route_b" && resp.Result.MeanHeldOutPSNR >= minPSNR
	if job.Route == "route_d" && resp.Result.CaptureAudit != nil {
		if sfmOK, ok := resp.Result.CaptureAudit["sfm_same_submodel"].(bool); ok {
			camRegOK = sfmOK
		}
	}
	auditMap := map[string]bool{
		"spz_decodable":       spzDecodable,
		"glb_geometry":        glbGeom,
		"glb_materials":       glbMat,
		"uv0":                 hasUV0,
		"uv1":                 hasUV1,
		"camera_registration": camRegOK,
	}
	resultPayload := map[string]any{
		"schema_version":        "1.2",
		"route":                 job.Route,
		"purpose":               resp.Result.Purpose,
		"engine_version":        resp.Result.EngineVersion,
		"total_seconds":         resp.Result.ElapsedSec,
		"peak_vram_mib":         resp.Result.PeakVRAMMiB,
		"mean_held_out_psnr":    resp.Result.MeanHeldOutPSNR,
		"max_empty_pixel_ratio": resp.Result.MaxEmptyPixelRatio,
		"exported_gaussians":    resp.Result.ExportedGaussians,
		"spz_bytes":             primaryReceipt.SizeBytes,
		"spz_path":              primaryPath,
		"spz_sha256":            primaryReceipt.SHA256,
		"output_preview":        resp.Result.OutputPreview,
		"store_id":              primaryReceipt.StoreID,
		"asset_id":              primaryReceipt.ArtifactID,
		"asset_version_id":      primaryReceipt.VersionID,
		"upload_id":             primaryReceipt.UploadID,
		"write_id":              baseWriteID,
		"completed_at":          time.Now().UTC().Format(time.RFC3339),
		"files":                 uploadedFiles,
		"audit":                 auditMap,
	}
	if resp.Result.CaptureAudit != nil {
		resultPayload["capture_audit"] = resp.Result.CaptureAudit
	}
	rawResult, _ := json.Marshal(resultPayload)
	log.Printf("world-mcp worker job=%s stage=completed files=%d spz_decodable=%v uv1=%v", job.JobID, len(uploadedFiles), spzDecodable, hasUV1)
	return w.store.UpdateState(ctx, job.JobID, "succeeded", "completed", lease.LeaseID, rawResult)
}
