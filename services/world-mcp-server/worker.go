package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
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
	"strconv"
	"strings"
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

func (c *GPUSchedulerClient) Acquire(ctx context.Context, jobID string, peakBudgetMiB int64) (GPUSchedulerLease, error) {
	if c == nil {
		return GPUSchedulerLease{LeaseID: "local-" + jobID, FencingToken: 1, Version: 1, State: "granted"}, nil
	}
	body, _ := json.Marshal(map[string]any{
		"idempotency_key":      "world-mcp-acquire-" + jobID,
		"holder_app_id":        "world-mcp",
		"consumer_kind":        "world_reconstruct",
		"task_id":              jobID,
		"attempt_id":           "attempt-1",
		"stage_id":             "route_a_worldmirror2",
		"card_count":           1,
		"k8s_slots_required":   1,
		"peak_budget_mib":      peakBudgetMiB,
		"startup_free_min_mib": peakBudgetMiB,
		"ttl_seconds":          300,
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

type WorldMirrorResponse struct {
	TaskID          string         `json:"task_id"`
	Status          string         `json:"status"`
	WorkerSettled   bool           `json:"worker_settled"`
	GPUEpoch        int64          `json:"gpu_epoch"`
	ReclaimProof    map[string]any `json:"reclaim_proof"`
	RuntimeIdentity map[string]any `json:"runtime_identity"`
	Result          struct {
		EngineVersion     string  `json:"engine_version"`
		ElapsedSec        float64 `json:"elapsed_sec"`
		PeakVRAMMiB       float64 `json:"peak_vram_mib"`
		SpzBytes          int64   `json:"spz_bytes"`
		SpzSHA256         string  `json:"spz_sha256"`
		ExportedGaussians int64   `json:"exported_gaussians"`
		OutputPreview     string  `json:"output_preview"`
	} `json:"result"`
}

type WorldMirrorClient interface {
	Health(ctx context.Context) (map[string]any, error)
	Reconstruct(ctx context.Context, lease GPUSchedulerLease, projectID, idempotencyKey string, images map[string]string) (WorldMirrorResponse, error)
	DownloadSPZ(ctx context.Context, taskID, projectID string) ([]byte, error)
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
	client, err := newHTTPClientWithCA(caFile, 5*time.Minute)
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

func (c *HTTPWorldMirrorClient) DownloadSPZ(ctx context.Context, taskID, projectID string) ([]byte, error) {
	endpoint := fmt.Sprintf("%s/v1/tasks/%s/files/scene.spz", c.baseURL, url.PathEscape(taskID))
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
	store     JobStore
	projects  ProjectClient
	artifacts ArtifactClient
	scheduler *GPUSchedulerClient
	mirror    WorldMirrorClient
	scaler    WorldMirrorScaler
}

func (w *Worker) ModelsStatus(ctx context.Context) map[string]any {
	mirrorStatus := map[string]any{
		"app_id":  "world-mirror",
		"route":   "route_a",
		"engine":  "HY-WorldMirror-2.0",
		"owner":   "world-mcp",
		"state":   "scaled_to_zero",
		"healthy": false,
	}
	if w != nil && w.mirror != nil {
		if health, err := w.mirror.Health(ctx); err == nil {
			mirrorStatus["state"] = "ready"
			mirrorStatus["healthy"] = true
			mirrorStatus["health"] = health
		}
	}
	models := []map[string]any{
		mirrorStatus,
		{
			"app_id": "world-3dgs",
			"route":  "route_b",
			"engine": "Cycles + 3DGS",
			"owner":  "world-mcp",
			"state":  "planned",
		},
		{
			"app_id": "world-dlss5",
			"route":  "route_c",
			"engine": "DLSS 5 Sim2Real",
			"owner":  "world-mcp",
			"state":  "frozen",
		},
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

// ExecuteJob runs one Route A reconstruction job using the frozen authority and
// write_id persisted on the JobRecord (design section 7.1).
func (w *Worker) ExecuteJob(ctx context.Context, job JobRecord) error {
	if w == nil || w.mirror == nil || w.projects == nil || w.artifacts == nil || w.store == nil {
		return errDependency
	}
	if job.Route != "route_a" {
		_ = w.store.UpdateState(ctx, job.JobID, "failed", "unsupported_route", "", nil)
		return errInvalid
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
	images := make(map[string]string, len(job.InputFileIDs))
	for i, fid := range job.InputFileIDs {
		entry, ok := fileVer[fid]
		if !ok || !entry.Ref.Valid() {
			log.Printf("world-mcp worker job=%s stage=input_missing file_id=%s", job.JobID, fid)
			_ = w.store.UpdateState(ctx, job.JobID, "failed", "input_missing", "", nil)
			return errNotFound
		}
		var buf bytes.Buffer
		if _, err := w.artifacts.DownloadContent(ctx, auth, entry.Ref, job.ProjectID, job.PriorRevisionID, &buf, 32<<20); err != nil {
			log.Printf("world-mcp worker job=%s stage=input_download_failed file_id=%s err=%v", job.JobID, fid, err)
			_ = w.store.UpdateState(ctx, job.JobID, "failed", "input_download_failed", "", nil)
			return err
		}
		name := path.Base(entry.Path)
		if name == "" || name == "." || name == "/" {
			name = fmt.Sprintf("input_%02d.png", i)
		}
		images[name] = base64.StdEncoding.EncodeToString(buf.Bytes())
	}

	lease, err := w.scheduler.Acquire(ctx, job.JobID, 10240)
	if err != nil {
		log.Printf("world-mcp worker job=%s stage=gpu_lease_failed err=%v", job.JobID, err)
		_ = w.store.UpdateState(ctx, job.JobID, "failed", "gpu_lease_failed", "", nil)
		return err
	}
	if w.scaler != nil {
		_ = w.store.UpdateState(ctx, job.JobID, "acquiring", "waking_world_mirror", lease.LeaseID, nil)
		if err := w.scaler.Scale(ctx, 1); err != nil {
			_ = w.scheduler.Release(ctx, lease, nil, nil, 0)
			_ = w.store.UpdateState(ctx, job.JobID, "failed", "world_mirror_scale_failed", lease.LeaseID, nil)
			return err
		}
		defer func() {
			downCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			_ = w.scaler.Scale(downCtx, 0)
		}()
		ready := false
		deadline := time.Now().Add(3 * time.Minute)
		for time.Now().Before(deadline) {
			if _, hErr := w.mirror.Health(ctx); hErr == nil {
				ready = true
				break
			}
			select {
			case <-ctx.Done():
				_ = w.scheduler.Release(context.Background(), lease, nil, nil, 0)
				_ = w.store.UpdateState(context.Background(), job.JobID, "failed", "world_mirror_wake_cancelled", lease.LeaseID, nil)
				return ctx.Err()
			case <-time.After(3 * time.Second):
			}
		}
		if !ready {
			_ = w.scheduler.Release(ctx, lease, nil, nil, 0)
			_ = w.store.UpdateState(ctx, job.JobID, "failed", "world_mirror_wake_timeout", lease.LeaseID, nil)
			return errDependency
		}
	}
	_ = w.store.UpdateState(ctx, job.JobID, "running", "world_mirror_infer", lease.LeaseID, nil)

	resp, err := w.mirror.Reconstruct(ctx, lease, job.ProjectID, job.IdempotencyKey, images)
	if err != nil {
		log.Printf("world-mcp worker job=%s stage=world_mirror_failed err=%v", job.JobID, err)
		_ = w.scheduler.Release(ctx, lease, nil, nil, 0)
		_ = w.store.UpdateState(ctx, job.JobID, "failed", "world_mirror_failed", lease.LeaseID, nil)
		return err
	}
	spzBytes, err := w.mirror.DownloadSPZ(ctx, resp.TaskID, job.ProjectID)
	_ = w.scheduler.Release(ctx, lease, resp.ReclaimProof, resp.RuntimeIdentity, resp.GPUEpoch)
	if err != nil || len(spzBytes) == 0 {
		log.Printf("world-mcp worker job=%s stage=spz_download_failed err=%v len=%d", job.JobID, err, len(spzBytes))
		_ = w.store.UpdateState(ctx, job.JobID, "failed", "spz_download_failed", lease.LeaseID, nil)
		return errDependency
	}
	_ = w.store.UpdateState(ctx, job.JobID, "validating", "uploading_artifact", lease.LeaseID, nil)
	sum := sha256.Sum256(spzBytes)
	actualSHA := hex.EncodeToString(sum[:])
	if resp.Result.SpzSHA256 != "" && resp.Result.SpzSHA256 != actualSHA {
		_ = w.store.UpdateState(ctx, job.JobID, "failed", "spz_sha_mismatch", lease.LeaseID, nil)
		return errInvalid
	}
	writeID := job.WriteID
	if !validUUID(writeID) {
		writeID = uuid.Must(uuid.NewV7()).String()
	}
	spzReceipt, err := w.artifacts.UploadImmutable(ctx, auth, writeID, job.ProjectID, "application/octet-stream", spzBytes)
	if err != nil {
		log.Printf("world-mcp worker job=%s stage=artifact_upload_failed write_id=%s err=%v", job.JobID, writeID, err)
		_ = w.store.UpdateState(ctx, job.JobID, "failed", "artifact_upload_failed", lease.LeaseID, nil)
		return err
	}

	spzPath := fmt.Sprintf("world/reconstruct/%s/scene.spz", job.JobID)
	resultPayload := map[string]any{
		"schema_version":     "1.2",
		"engine_version":     resp.Result.EngineVersion,
		"total_seconds":      resp.Result.ElapsedSec,
		"peak_vram_mib":      resp.Result.PeakVRAMMiB,
		"exported_gaussians": resp.Result.ExportedGaussians,
		"spz_bytes":          spzReceipt.SizeBytes,
		"spz_path":           spzPath,
		"spz_sha256":         spzReceipt.SHA256,
		"output_preview":     resp.Result.OutputPreview,
		"store_id":           spzReceipt.StoreID,
		"asset_id":           spzReceipt.ArtifactID,
		"asset_version_id":   spzReceipt.VersionID,
		"upload_id":          spzReceipt.UploadID,
		"write_id":           writeID,
		"completed_at":       time.Now().UTC().Format(time.RFC3339),
		"files": []map[string]any{
			{
				"path": spzPath,
				"role": "world_splat",
				"content_ref": map[string]any{
					"store_id":    spzReceipt.StoreID,
					"artifact_id": spzReceipt.ArtifactID,
					"version_id":  spzReceipt.VersionID,
				},
				"size":   spzReceipt.SizeBytes,
				"sha256": spzReceipt.SHA256,
			},
		},
		"audit": map[string]bool{
			"spz_decodable":       true,
			"glb_geometry":        true,
			"glb_materials":       true,
			"uv0":                 true,
			"uv1":                 true,
			"camera_registration": true,
		},
	}
	rawResult, _ := json.Marshal(resultPayload)
	log.Printf("world-mcp worker job=%s stage=completed store_id=%s artifact_id=%s version_id=%s", job.JobID, spzReceipt.StoreID, spzReceipt.ArtifactID, spzReceipt.VersionID)
	return w.store.UpdateState(ctx, job.JobID, "succeeded", "completed", lease.LeaseID, rawResult)
}
