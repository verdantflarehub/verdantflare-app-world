package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// StageLeaseDecision mirrors station-runtime scheduler.LeaseDecision.
type StageLeaseDecision struct {
	NeverGranted   bool     `json:"never_granted"`
	LeaseID        string   `json:"lease_id"`
	State          string   `json:"state"`
	HolderAppID    string   `json:"holder_app_id"`
	NodeUID        string   `json:"node_uid"`
	PodUID         string   `json:"pod_uid,omitempty"`
	ContainerID    string   `json:"container_id,omitempty"`
	BootID         string   `json:"boot_id,omitempty"`
	GPUUUID        string   `json:"gpu_uuid,omitempty"`
	GPUUUIDs       []string `json:"gpu_uuids"`
	FencingToken   int64    `json:"fencing_token"`
	BlockingReason string   `json:"blocking_reason"`
	ExpiresAt      string   `json:"expires_at"`
	Version        int64    `json:"version"`
}

// Granted reports whether the decision authorizes warming (HTTP 200 with an
// active compute state). 202 queued/draining decisions never authorize warm.
func (d StageLeaseDecision) Granted() bool {
	return (d.State == "leased" || d.State == "running") && d.FencingToken > 0 && len(d.GPUUUIDs) > 0
}

func (d StageLeaseDecision) Terminal() bool { return d.State == "released" || d.State == "expired" }

var (
	errLeaseVersionConflict = errors.New("LEASE_VERSION_CONFLICT")
	errLeaseFencingRevoked  = errors.New("FENCING_TOKEN_REVOKED")
	errLeaseNotActive       = errors.New("LEASE_NOT_ACTIVE")
	errLeaseWorkerUnsettled = errors.New("WORKER_NOT_SETTLED")
	errLeaseNotFound        = errors.New("LEASE_NOT_FOUND")
	errLeaseIdemConflict    = errors.New("LEASE_IDEMPOTENCY_CONFLICT")
	errLeaseNodeUnknown     = errors.New("UNKNOWN_NODE_STATE")
	errLeaseQuarantined     = errors.New("RECLAIM_FAILED_QUARANTINED")
	errLeaseForbidden       = errors.New("CALLER_IDENTITY_MISMATCH")
	errLeaseTopology        = errors.New("TOPOLOGY_UNSATISFIABLE")
)

func mapLeaseError(status int, body []byte) error {
	var doc struct {
		ErrorCode string `json:"error_code"`
		Code      string `json:"code"`
	}
	_ = json.Unmarshal(body, &doc)
	code := doc.ErrorCode
	if code == "" {
		code = doc.Code
	}
	switch code {
	case "LEASE_VERSION_CONFLICT":
		return errLeaseVersionConflict
	case "FENCING_TOKEN_REVOKED":
		return errLeaseFencingRevoked
	case "LEASE_NOT_ACTIVE":
		return errLeaseNotActive
	case "WORKER_NOT_SETTLED":
		return errLeaseWorkerUnsettled
	case "LEASE_NOT_FOUND":
		return errLeaseNotFound
	case "IDEMPOTENCY_CONFLICT":
		return errLeaseIdemConflict
	case "UNKNOWN_NODE_STATE":
		return errLeaseNodeUnknown
	case "RECLAIM_FAILED_QUARANTINED":
		return errLeaseQuarantined
	case "CALLER_IDENTITY_MISMATCH":
		return errLeaseForbidden
	case "TOPOLOGY_UNSATISFIABLE", "RESOURCE_EXHAUSTED":
		return errLeaseTopology
	}
	return fmt.Errorf("%w: lease call returned HTTP %d (%s)", errDependency, status, code)
}

// StageAcquireRequest is the acquire body (holder is forced by the control proxy).
type StageAcquireRequest struct {
	CandidateGPUUUIDs []string `json:"candidate_gpu_uuids,omitempty"`
	IdempotencyKey    string   `json:"idempotency_key"`
	ConsumerKind      string   `json:"consumer_kind"`
	TaskID            string   `json:"task_id"`
	AttemptID         string   `json:"attempt_id"`
	StageID           string   `json:"stage_id,omitempty"`
	CardCount         int      `json:"card_count"`
	K8sSlotsRequired  int      `json:"k8s_slots_required"`
	PeakBudgetMiB     int64    `json:"peak_budget_mib"`
	StartupFreeMiB    int64    `json:"startup_free_min_mib"`
	PriorityClass     string   `json:"priority_class"`
	TTLSeconds        int64    `json:"ttl_seconds"`
	RunNonce          string   `json:"run_nonce"`
}

type StageBindRequest struct {
	IdempotencyKey  string   `json:"idempotency_key"`
	FencingToken    int64    `json:"fencing_token"`
	ExpectedVersion int64    `json:"expected_version"`
	TTLSeconds      int64    `json:"ttl_seconds,omitempty"`
	NodeUID         string   `json:"node_uid,omitempty"`
	PodUID          string   `json:"pod_uid"`
	ContainerID     string   `json:"container_id"`
	BootID          string   `json:"boot_id"`
	ActualGPUUUIDs  []string `json:"actual_gpu_uuids"`
	RunNonce        string   `json:"run_nonce"`
}

type StageHeartbeatRequest struct {
	IdempotencyKey  string `json:"idempotency_key"`
	FencingToken    int64  `json:"fencing_token"`
	ExpectedVersion int64  `json:"expected_version"`
	TTLSeconds      int64  `json:"ttl_seconds,omitempty"`
	PodUID          string `json:"pod_uid,omitempty"`
	ContainerID     string `json:"container_id,omitempty"`
	BootID          string `json:"boot_id,omitempty"`
	RunNonce        string `json:"run_nonce"`
}

type StageReleaseRequest struct {
	IdempotencyKey  string         `json:"idempotency_key"`
	FencingToken    int64          `json:"fencing_token"`
	ExpectedVersion int64          `json:"expected_version"`
	WorkerSettled   bool           `json:"worker_settled"`
	PodUID          string         `json:"pod_uid,omitempty"`
	ContainerID     string         `json:"container_id,omitempty"`
	BootID          string         `json:"boot_id,omitempty"`
	ReclaimMode     string         `json:"reclaim_mode"`
	ReclaimProof    map[string]any `json:"reclaim_proof,omitempty"`
	RunNonce        string         `json:"run_nonce"`
}

// StageReclaimResult mirrors operatorengine.ReclaimResult.
type StageReclaimResult struct {
	AppID         string `json:"appId"`
	WorkerSettled bool   `json:"workerSettled"`
	ScaledToZero  bool   `json:"scaledToZero"`
}

// StageEngineStatus mirrors operatorengine.StatusSnapshot.
type StageEngineStatus struct {
	AppID           string `json:"appId"`
	Deployment      string `json:"deployment"`
	DesiredReplicas int32  `json:"desiredReplicas"`
	ReadyReplicas   int32  `json:"readyReplicas"`
}

// StageLeaseClient drives :5056 through the world-stage-ue5 control proxy so
// that world-stage-ue5 itself is the GPU holder (world-mcp never forges
// X-GPU-Holder-App-Id). Acquire returns the HTTP status to distinguish 200
// granted from 202 queued/draining.
type StageLeaseClient interface {
	Acquire(ctx context.Context, req StageAcquireRequest) (StageLeaseDecision, int, error)
	Get(ctx context.Context, leaseID string) (StageLeaseDecision, error)
	BindTarget(ctx context.Context, leaseID string, req StageBindRequest) (StageLeaseDecision, error)
	Heartbeat(ctx context.Context, leaseID string, req StageHeartbeatRequest) (StageLeaseDecision, error)
	Release(ctx context.Context, leaseID string, req StageReleaseRequest) (StageLeaseDecision, error)
}

// StageEngineClient drives POST /internal/v1/operator-engine/world-stage-ue5/*
// through the same control proxy (projected SA token, audience
// verdantflare-operator-engine).
type StageEngineClient interface {
	Warm(ctx context.Context, leaseID string) error
	Reclaim(ctx context.Context, leaseID string) (StageReclaimResult, error)
	Status(ctx context.Context) (StageEngineStatus, error)
}

// HTTPStageControlClient talks to services/world-stage-ue5-control.
type HTTPStageControlClient struct {
	baseURL string
	token   string
	client  *http.Client
}

func NewHTTPStageControlClient(baseURL, token, caFile string) (*HTTPStageControlClient, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmed == "" {
		return nil, nil
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("invalid WORLD_STAGE_UE5_CONTROL_URL")
	}
	if len(strings.TrimSpace(token)) < 16 {
		return nil, errors.New("WORLD_STAGE_UE5_CONTROL_TOKEN is required")
	}
	client, err := newHTTPClientWithCA(caFile, 30*time.Second)
	if err != nil {
		return nil, err
	}
	return &HTTPStageControlClient{baseURL: u.String(), token: strings.TrimSpace(token), client: client}, nil
}

func (c *HTTPStageControlClient) do(ctx context.Context, method, path string, body any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("X-User-Id", "world-mcp-server")
	req.Header.Set("X-Organization-Id", "world-mcp-server")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%w: %v", errDependency, err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, out, err
}

func (c *HTTPStageControlClient) leaseCall(ctx context.Context, method, path string, body any) (StageLeaseDecision, int, error) {
	status, raw, err := c.do(ctx, method, path, body)
	if err != nil {
		return StageLeaseDecision{}, 0, err
	}
	if status != http.StatusOK && status != http.StatusAccepted {
		return StageLeaseDecision{}, status, mapLeaseError(status, raw)
	}
	var dec StageLeaseDecision
	if err := json.Unmarshal(raw, &dec); err != nil || dec.LeaseID == "" {
		return StageLeaseDecision{}, status, fmt.Errorf("%w: malformed lease decision", errDependency)
	}
	return dec, status, nil
}

func (c *HTTPStageControlClient) Acquire(ctx context.Context, req StageAcquireRequest) (StageLeaseDecision, int, error) {
	return c.leaseCall(ctx, http.MethodPost, "/api/v1/leases/acquire", req)
}

func (c *HTTPStageControlClient) Get(ctx context.Context, leaseID string) (StageLeaseDecision, error) {
	d, _, err := c.leaseCall(ctx, http.MethodGet, "/api/v1/leases/"+url.PathEscape(leaseID), nil)
	return d, err
}

func (c *HTTPStageControlClient) BindTarget(ctx context.Context, leaseID string, req StageBindRequest) (StageLeaseDecision, error) {
	d, _, err := c.leaseCall(ctx, http.MethodPost, "/api/v1/leases/"+url.PathEscape(leaseID)+"/bind-target", req)
	return d, err
}

func (c *HTTPStageControlClient) Heartbeat(ctx context.Context, leaseID string, req StageHeartbeatRequest) (StageLeaseDecision, error) {
	d, _, err := c.leaseCall(ctx, http.MethodPost, "/api/v1/leases/"+url.PathEscape(leaseID)+"/heartbeat", req)
	return d, err
}

func (c *HTTPStageControlClient) Release(ctx context.Context, leaseID string, req StageReleaseRequest) (StageLeaseDecision, error) {
	d, _, err := c.leaseCall(ctx, http.MethodPost, "/api/v1/leases/"+url.PathEscape(leaseID)+"/release", req)
	return d, err
}

func (c *HTTPStageControlClient) Warm(ctx context.Context, leaseID string) error {
	status, raw, err := c.do(ctx, http.MethodPost, "/api/v1/engine/warm", map[string]string{"leaseId": leaseID})
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("%w: warm returned HTTP %d %s", errDependency, status, strings.TrimSpace(string(raw)))
	}
	return nil
}

func (c *HTTPStageControlClient) Reclaim(ctx context.Context, leaseID string) (StageReclaimResult, error) {
	status, raw, err := c.do(ctx, http.MethodPost, "/api/v1/engine/reclaim", map[string]string{"leaseId": leaseID})
	if err != nil {
		return StageReclaimResult{}, err
	}
	if status != http.StatusOK {
		return StageReclaimResult{}, fmt.Errorf("%w: reclaim returned HTTP %d", errDependency, status)
	}
	var out StageReclaimResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return StageReclaimResult{}, fmt.Errorf("%w: malformed reclaim result", errDependency)
	}
	return out, nil
}

func (c *HTTPStageControlClient) Status(ctx context.Context) (StageEngineStatus, error) {
	status, raw, err := c.do(ctx, http.MethodGet, "/api/v1/engine/status", nil)
	if err != nil {
		return StageEngineStatus{}, err
	}
	if status != http.StatusOK {
		return StageEngineStatus{}, fmt.Errorf("%w: status returned HTTP %d", errDependency, status)
	}
	var out StageEngineStatus
	if err := json.Unmarshal(raw, &out); err != nil {
		return StageEngineStatus{}, fmt.Errorf("%w: malformed engine status", errDependency)
	}
	return out, nil
}

var _ StageLeaseClient = (*HTTPStageControlClient)(nil)
var _ StageEngineClient = (*HTTPStageControlClient)(nil)
