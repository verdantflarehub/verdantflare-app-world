package operatorcontrol

// world-stage-ue5 control proxy support (live-stage design §5.1, §5.5).
//
// world-mcp-server owns the business session, but the GPU holder for the
// world-stage-ue5 Deployment must be world-stage-ue5 itself. This proxy is the
// only party that talks to :5056 for that holder: it authenticates world-mcp
// with the Studio service bearer, forces holder_app_id / X-GPU-Holder-App-Id to
// its own AppID (never trusting the caller), and forwards to the scheduler
// with its own projected ServiceAccount credential.

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

const (
	leaseProxyPrefix   = "/api/v1/leases"
	schedulerLeasePath = "/internal/v1/gpu-scheduler/leases"
	maxLeaseBodyBytes  = 64 << 10
)

var leaseIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// WorldStageUE5Spec describes the L1 live-stage operator. Its MCP tools are
// exposed by world-mcp (world.stage.*); the control plane itself exposes none.
// StageWorkload selects only a configured UE5 runtime.
func StageWorkload(id string) string {
	if id == "world-stage-ue5-2" {
		return id
	}
	return "world-stage-ue5"
}
func WorldStageUE5Spec() OperatorSpec {
	return OperatorSpec{
		AppID:       "world-stage-ue5",
		AppVersion:  "0.1.0",
		DisplayName: "UE5 Live Stage",
		Subtitle:    "UE5.5.4 Nanite + Hardware Lumen L1 实时活片场（单 GPU 运行时，DLSS 5 可插拔增强）。",
		GPUCount:    1,
	}
}

// LeaseProxy forwards :5056 lease routes on behalf of the operator holder.
type LeaseProxy struct {
	SchedulerURL string
	HolderAppID  string
	// TokenPath is re-read per request (projected tokens rotate); Token is a
	// static fallback for non-projected credentials.
	TokenPath string
	Token     string
	Client    *http.Client
}

// NewLeaseProxyFromEnv configures the proxy from GPU_SCHEDULER_URL (falling back
// to STATION_RUNTIME_URL) and GPU_SCHEDULER_TOKEN_PATH / GPU_SCHEDULER_TOKEN
// (falling back to the projected OPERATOR_ENGINE_TOKEN_PATH). Returns nil when unset.
func NewLeaseProxyFromEnv(appID string, getenv func(string) string) *LeaseProxy {
	base := strings.TrimRight(strings.TrimSpace(getenv("GPU_SCHEDULER_URL")), "/")
	if base == "" {
		base = strings.TrimRight(strings.TrimSpace(getenv("STATION_RUNTIME_URL")), "/")
	}
	if base == "" {
		return nil
	}
	tokPath := strings.TrimSpace(getenv("GPU_SCHEDULER_TOKEN_PATH"))
	tok := strings.TrimSpace(getenv("GPU_SCHEDULER_TOKEN"))
	if tokPath == "" && tok == "" {
		tokPath = strings.TrimSpace(getenv("OPERATOR_ENGINE_TOKEN_PATH"))
		if tokPath == "" {
			tokPath = "/var/run/secrets/verdantflare/operator-engine/token"
		}
	}
	return &LeaseProxy{
		SchedulerURL: base,
		HolderAppID:  appID,
		TokenPath:    tokPath,
		Token:        tok,
		Client:       &http.Client{Timeout: 30 * time.Second},
	}
}

func (p *LeaseProxy) bearer() (string, error) {
	if p.TokenPath != "" {
		raw, err := os.ReadFile(p.TokenPath)
		if err != nil {
			return "", errors.New("scheduler credential unavailable")
		}
		if tok := strings.TrimSpace(string(raw)); tok != "" {
			return tok, nil
		}
	}
	if p.Token != "" {
		return p.Token, nil
	}
	return "", errors.New("scheduler credential unavailable")
}

func (s *Server) handleLeases(w http.ResponseWriter, r *http.Request) {
	p := s.LeaseProxy
	if p == nil || p.SchedulerURL == "" {
		writeErr(w, http.StatusServiceUnavailable, "LEASE_PROXY_UNAVAILABLE", "lease proxy not configured")
		return
	}
	if !s.hasValidStudioBearer(r) {
		writeErr(w, http.StatusForbidden, "PERMISSION_DENIED", "service bearer required")
		return
	}
	tail := strings.TrimPrefix(r.URL.Path, leaseProxyPrefix)
	parts := strings.Split(strings.TrimPrefix(tail, "/"), "/")
	upstream := ""
	switch {
	case r.Method == http.MethodPost && len(parts) == 1 && parts[0] == "acquire":
		upstream = schedulerLeasePath + "/acquire"
	case r.Method == http.MethodGet && len(parts) == 1 && leaseIDPattern.MatchString(parts[0]) && parts[0] != "acquire":
		upstream = schedulerLeasePath + "/" + parts[0]
	case r.Method == http.MethodPost && len(parts) == 2 && leaseIDPattern.MatchString(parts[0]) && (parts[1] == "bind-target" || parts[1] == "heartbeat" || parts[1] == "release"):
		upstream = schedulerLeasePath + "/" + parts[0] + "/" + parts[1]
	default:
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "unsupported lease route")
		return
	}
	var body []byte
	if r.Method == http.MethodPost {
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxLeaseBodyBytes+1))
		if err != nil || len(raw) > maxLeaseBodyBytes {
			writeErr(w, http.StatusBadRequest, "INVALID_REQUEST", "lease body too large or unreadable")
			return
		}
		var doc map[string]any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&doc); err != nil || doc == nil || dec.More() {
			writeErr(w, http.StatusBadRequest, "INVALID_REQUEST", "lease body must be one JSON object")
			return
		}
		if holder, ok := doc["holder_app_id"]; ok {
			if hs, _ := holder.(string); hs != p.HolderAppID {
				writeErr(w, http.StatusForbidden, "CALLER_IDENTITY_MISMATCH", "holder_app_id is fixed to the operator application")
				return
			}
		}
		if strings.HasSuffix(upstream, "/acquire") {
			doc["holder_app_id"] = p.HolderAppID
		}
		if body, err = json.Marshal(doc); err != nil {
			writeErr(w, http.StatusBadRequest, "INVALID_REQUEST", "lease body unencodable")
			return
		}
	}
	tok, err := p.bearer()
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "LEASE_PROXY_UNAVAILABLE", err.Error())
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, p.SchedulerURL+upstream, bytes.NewReader(body))
	if err != nil {
		writeErr(w, http.StatusBadGateway, "SCHEDULER_UNAVAILABLE", "invalid scheduler request")
		return
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-GPU-Holder-App-Id", p.HolderAppID)
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "SCHEDULER_UNAVAILABLE", "scheduler unreachable")
		return
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(out)
}
