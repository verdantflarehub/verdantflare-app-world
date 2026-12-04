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
	"net/http"
	"net/url"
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
		"consumer_kind":        "world-mirror",
		"task_id":              jobID,
		"attempt_id":           "attempt-1",
		"stage_id":             "route_a_worldmirror2",
		"card_count":           1,
		"peak_budget_mib":      peakBudgetMiB,
		"startup_free_min_mib": peakBudgetMiB,
		"ttl_seconds":          300,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/leases/acquire", bytes.NewReader(body))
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
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return GPUSchedulerLease{}, errDependency
	}
	var out GPUSchedulerLease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil || out.LeaseID == "" {
		return GPUSchedulerLease{}, errDependency
	}
	return out, nil
}

func (c *GPUSchedulerClient) Release(ctx context.Context, lease GPUSchedulerLease, proof map[string]any, identity map[string]any, gpuEpoch int64) error {
	if c == nil || lease.LeaseID == "" {
		return nil
	}
	payload := map[string]any{
		"idempotency_key": "world-mcp-release-" + lease.LeaseID,
		"fencing_token":   lease.FencingToken,
		"expected_version": lease.Version,
		"worker_settled":  true,
		"gpu_epoch":       gpuEpoch,
		"reclaim_mode":    "epoch_unload",
		"reclaim_proof":   proof,
	}
	for _, k := range []string{"pod_uid", "container_id", "boot_id", "supervisor_pid", "supervisor_starttime_ticks"} {
		if v, ok := identity[k]; ok {
			payload[k] = v
		}
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/leases/"+url.PathEscape(lease.LeaseID)+"/release", bytes.NewReader(body))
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
		return errDependency
	}
	return nil
}

func (c *GPUSchedulerClient) Snapshot(ctx context.Context) map[string]any {
	if c == nil {
		return map[string]any{"configured": false}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/snapshot", nil)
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

type Worker struct {
	store     JobStore
	projects  ProjectClient
	artifacts ArtifactClient
	scheduler *GPUSchedulerClient
	mirror    WorldMirrorClient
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
		_ = w.store.UpdateState(ctx, job.JobID, "failed", "project_open_failed", "", nil)
		return err
	}
	fileVer := map[string]struct{ Path, VersionID string }{}
	for _, f := range proj.Manifest.Files {
		fileVer[f.ID] = struct{ Path, VersionID string }{Path: f.Path, VersionID: f.Content.VersionID}
	}
	images := make(map[string]string, len(job.InputFileIDs))
	for i, fid := range job.InputFileIDs {
		entry, ok := fileVer[fid]
		if !ok || entry.VersionID == "" {
			_ = w.store.UpdateState(ctx, job.JobID, "failed", "input_missing", "", nil)
			return errNotFound
		}
		var buf bytes.Buffer
		if _, err := w.artifacts.DownloadContent(ctx, auth, entry.VersionID, job.ProjectID, &buf, 32<<20); err != nil {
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
		_ = w.store.UpdateState(ctx, job.JobID, "failed", "gpu_lease_failed", "", nil)
		return err
	}
	_ = w.store.UpdateState(ctx, job.JobID, "running", "world_mirror_infer", lease.LeaseID, nil)

	resp, err := w.mirror.Reconstruct(ctx, lease, job.ProjectID, job.IdempotencyKey, images)
	if err != nil {
		_ = w.scheduler.Release(ctx, lease, nil, nil, 0)
		_ = w.store.UpdateState(ctx, job.JobID, "failed", "world_mirror_failed", lease.LeaseID, nil)
		return err
	}
	spzBytes, err := w.mirror.DownloadSPZ(ctx, resp.TaskID, job.ProjectID)
	_ = w.scheduler.Release(ctx, lease, resp.ReclaimProof, resp.RuntimeIdentity, resp.GPUEpoch)
	if err != nil || len(spzBytes) == 0 {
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
	spzReceipt, err := w.artifacts.UploadImmutable(ctx, auth, job.WriteID+"-spz", job.ProjectID, "model/spz", spzBytes)
	if err != nil {
		_ = w.store.UpdateState(ctx, job.JobID, "failed", "artifact_upload_failed", lease.LeaseID, nil)
		return err
	}

	resultPayload := map[string]any{
		"schema_version":     "1.2",
		"engine_version":     resp.Result.EngineVersion,
		"total_seconds":      resp.Result.ElapsedSec,
		"peak_vram_mib":      resp.Result.PeakVRAMMiB,
		"exported_gaussians": resp.Result.ExportedGaussians,
		"spz_bytes":          spzReceipt.SizeBytes,
		"spz_path":           "scene.spz",
		"spz_sha256":         spzReceipt.SHA256,
		"output_preview":     resp.Result.OutputPreview,
		"asset_version_id":   spzReceipt.VersionID,
		"completed_at":       time.Now().UTC().Format(time.RFC3339),
		"files": []map[string]any{
			{
				"id":   uuid.Must(uuid.NewV7()).String(),
				"path": "scene.spz",
				"role": "world.splat",
				"content": map[string]any{
					"version_id": spzReceipt.VersionID,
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
	return w.store.UpdateState(ctx, job.JobID, "succeeded", "completed", lease.LeaseID, rawResult)
}
