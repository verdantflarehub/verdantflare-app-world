// Package operatorcontrol implements the shared lightweight CPU-only control plane
// for VerdantFlare World Operator Apps (world-mirror, world-3dgs, world-dlss5, world-capture).
package operatorcontrol

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

//go:embed dashboard.html
var embeddedDashboardHTML string

const maxLogBytes = 64 << 10
const maxEventsCount = 50

var (
	reBearer    = regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._~+/=-]+`)
	reSecretKV  = regexp.MustCompile(`(?i)((?:token|password|passwd|secret|cookie|set-cookie|api[_-]?key)\s*[:=]\s*)([^\s,;'"&]+)`)
	reSignedURL = regexp.MustCompile(`(?i)([?&](?:X-Amz-Signature|X-Amz-Credential|Signature|sig|token|access_token)=)[^&\s'"]+`)
)

func SanitizeAndCapLogs(raw string) string {
	s := reBearer.ReplaceAllString(raw, "${1}[REDACTED]")
	s = reSecretKV.ReplaceAllString(s, "${1}[REDACTED]")
	s = reSignedURL.ReplaceAllString(s, "${1}[REDACTED]")
	b := []byte(s)
	if len(b) > maxLogBytes {
		b = b[len(b)-maxLogBytes:]
	}
	return string(b)
}

type ToolSpec struct {
	Name           string
	Description    string
	InputSchema    map[string]any
	RequiredFields []string
}

type OperatorSpec struct {
	AppID       string
	AppVersion  string
	ServiceName string
	DisplayName string
	Subtitle    string
	GPUCount    int
	Tool        ToolSpec
	Tools       []ToolSpec
}

func (s OperatorSpec) EffectiveServiceName() string {
	if strings.TrimSpace(s.ServiceName) != "" {
		return strings.TrimSpace(s.ServiceName)
	}
	return strings.TrimSpace(s.AppID) + "-control"
}

func (s OperatorSpec) EffectiveTools() []ToolSpec {
	if len(s.Tools) > 0 {
		return s.Tools
	}
	if strings.TrimSpace(s.Tool.Name) != "" {
		return []ToolSpec{s.Tool, budgetSpec(s.Tool)}
	}
	return nil
}

type TaskRecord struct {
	TaskID         string         `json:"taskId"`
	AppID          string         `json:"appId"`
	Source         string         `json:"source"`
	UserID         string         `json:"userId"`
	OrganizationID string         `json:"organizationId"`
	ProjectID      string         `json:"projectId"`
	IdempotencyKey string         `json:"idempotencyKey,omitempty"`
	ParamsDigest   string         `json:"paramsDigest,omitempty"`
	Status         string         `json:"status"`
	Params         map[string]any `json:"params,omitempty"`
	Result         map[string]any `json:"result,omitempty"`
	CreatedAt      string         `json:"createdAt"`
	UpdatedAt      string         `json:"updatedAt"`
}

type RuntimeForwarder interface {
	Forward(ctx context.Context, method, subPath string, body []byte) (int, []byte, error)
}

type LeaseGrant struct {
	LeaseID  string `json:"lease_id"`
	GPUCount int    `json:"card_count"`
}

type LeaseClient interface {
	Acquire(ctx context.Context, appID, taskID string, gpuCount int) (LeaseGrant, error)
	Release(ctx context.Context, leaseID string) error
}

type Server struct {
	Spec        OperatorSpec
	AppVersion  string
	StudioToken string
	Store       TaskStore
	Runtime     RuntimeForwarder
	Leases      LeaseClient
	LeaseProxy  *LeaseProxy
	IsStopped   func(ctx context.Context) bool
	Execute     func(ctx context.Context, task TaskRecord, lease *LeaseGrant) (map[string]any, error)

	mu    sync.Mutex
	seq   int
	tasks []TaskRecord
}

func worldInputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"project_id":        map[string]any{"type": "string"},
			"prior_revision_id": map[string]any{"type": "string"},
			"route":             map[string]any{"type": "string"},
			"input_file_ids":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"idempotency_key":   map[string]any{"type": "string"},
			"request_id":        map[string]any{"type": "string"},
		},
		"required": []string{"project_id", "prior_revision_id", "input_file_ids"},
	}
}

func WorldMirrorSpec() OperatorSpec {
	return OperatorSpec{
		AppID:       "world-mirror",
		AppVersion:  "0.2.5",
		DisplayName: "HY-WorldMirror 2.0",
		Subtitle:    "多视角场景快速三维高斯重建算子应用（路线 A）。",
		GPUCount:    1,
		Tool: ToolSpec{
			Name:           "worldmirror.reconstruct",
			Description:    "Reconstruct 3DGS SPZ scene from multi-view images via HY-WorldMirror 2.0.",
			RequiredFields: []string{"project_id", "prior_revision_id", "input_file_ids"},
			InputSchema:    worldInputSchema(),
		},
	}
}

func World3DGSSpec() OperatorSpec {
	return OperatorSpec{
		AppID:       "world-3dgs",
		AppVersion:  "0.2.5",
		DisplayName: "Cycles Dual-UV + 3DGS",
		Subtitle:    "OptiX Cycles 双套 UV 网格与迭代 3DGS 双层片场重建算子应用（路线 B）。",
		GPUCount:    1,
		Tool: ToolSpec{
			Name:           "world3dgs.reconstruct",
			Description:    "Reconstruct AAA Dual-UV GLB + iterative gsplat 3DGS scene package.",
			RequiredFields: []string{"project_id", "prior_revision_id", "input_file_ids"},
			InputSchema:    worldInputSchema(),
		},
	}
}

func WorldDLSS5Spec() OperatorSpec {
	return OperatorSpec{
		AppID:       "world-dlss5",
		AppVersion:  "0.2.7",
		DisplayName: "DLSS 5 Sim2Real",
		Subtitle:    "停帧与六机位鸟瞰图神经渲染增强算子应用（路线 C）。",
		GPUCount:    1,
		Tool: ToolSpec{
			Name:           "worlddlss5.enhance",
			Description:    "Enhance whitebox stills and 6-Cam BEV views via DLSS 5 Sim2Real.",
			RequiredFields: []string{"project_id", "prior_revision_id", "input_file_ids"},
			InputSchema:    worldInputSchema(),
		},
	}
}

func WorldCaptureSpec() OperatorSpec {
	return OperatorSpec{
		AppID:       "world-capture",
		AppVersion:  "0.1.24",
		DisplayName: "World Capture Real-Capture",
		Subtitle:    "实拍照片与视频 GLOMAP + 3DGS + 网格底稿重建算子应用（路线 D · 实验）。",
		GPUCount:    1,
		Tool: ToolSpec{
			Name:           "worldcapture.reconstruct",
			Description:    "Reconstruct real-capture 3DGS SPZ, Poisson mesh draft, and optional delighting via GLOMAP and official gsplat.",
			RequiredFields: []string{"project_id", "prior_revision_id", "input_file_ids"},
			InputSchema:    worldInputSchema(),
		},
	}
}

func NewServer(spec OperatorSpec) *Server {
	return &Server{Spec: spec}
}

func (s *Server) EffectiveAppVersion() string {
	if v := strings.TrimSpace(s.AppVersion); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("VF_APP_VERSION")); v != "" {
		return v
	}
	if v := strings.TrimSpace(s.Spec.AppVersion); v != "" {
		return v
	}
	return "0.1.5"
}

func (s *Server) InitStoreFromEnv(ctx context.Context) error {
	if s.Store != nil {
		return nil
	}
	pgStore, configured, err := OpenPostgresTaskStoreFromEnv(ctx, s.Spec.AppID, os.Getenv)
	if err != nil {
		return err
	}
	if configured && pgStore != nil {
		s.Store = pgStore
	}
	return nil
}

func (s *Server) Close() {
	if s != nil && s.Store != nil {
		s.Store.Close()
	}
}

func contextPlaceholder() context.Context { return context.Background() }
func withShortTimeout(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
}

func (s *Server) renderDashboardHTML() string {
	normalized := strings.ReplaceAll(embeddedDashboardHTML, "\r\n", "\n")
	return strings.NewReplacer(
		"{{TITLE}}", s.Spec.DisplayName,
		"{{SUBTITLE}}", s.Spec.Subtitle,
		"{{APP_ID}}", s.Spec.AppID,
	).Replace(normalized)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/healthz" {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "appId": s.Spec.AppID, "version": s.EffectiveAppVersion()})
		return
	}
	if r.URL.Path == StudioDeclarationPath || r.URL.Path == StudioAssetIndexPath || strings.HasPrefix(r.URL.Path, StudioAssetPathPrefix) {
		s.handleStudio(w, r)
		return
	}
	if r.Method == http.MethodGet && (r.URL.Path == "/" || r.URL.Path == "/dashboard") {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, s.renderDashboardHTML())
		return
	}
	if r.URL.Path == "/mcp" && r.Method == http.MethodPost {
		s.handleMCP(w, r)
		return
	}
	if r.URL.Path == leaseProxyPrefix || strings.HasPrefix(r.URL.Path, leaseProxyPrefix+"/") {
		s.handleLeases(w, r)
		return
	}
	if r.URL.Path == holdProxyPrefix || strings.HasPrefix(r.URL.Path, holdProxyPrefix+"/") {
		s.handleHolds(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/v1/engine/") {
		s.handleEngine(w, r)
		return
	}
	if r.URL.Path == "/api/v1/tasks" || strings.HasPrefix(r.URL.Path, "/api/v1/tasks/") {
		s.handleTasks(w, r)
		return
	}
	writeErr(w, http.StatusNotFound, "NOT_FOUND", "route not found")
}

func (s *Server) handleEngine(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(r.Header.Get("X-User-Id")) == "" || strings.TrimSpace(r.Header.Get("X-Organization-Id")) == "" {
		writeErr(w, http.StatusUnauthorized, "UNAUTHENTICATED", "missing identity headers")
		return
	}
	sub := strings.TrimPrefix(r.URL.Path, "/api/v1/engine/")
	querySub := sub
	if strings.HasPrefix(sub, "logs/") {
		container := strings.TrimPrefix(sub, "logs/")
		sub = "logs"
		querySub = "logs?container=" + container
	} else if r.URL.RawQuery != "" {
		querySub = sub + "?" + r.URL.RawQuery
	}
	if r.Method != http.MethodGet {
		if !strings.EqualFold(strings.TrimSpace(r.Header.Get("X-App-Manage")), "true") && !s.hasValidStudioBearer(r) {
			writeErr(w, http.StatusForbidden, "PERMISSION_DENIED", "app:manage required")
			return
		}
		if sub != "reclaim" && !strings.HasPrefix(sub, "jobs/") && s.IsStopped != nil && s.IsStopped(r.Context()) {
			writeErr(w, http.StatusConflict, "APP_STOPPED", "application is stopped")
			return
		}
	}
	if s.Runtime == nil {
		writeErr(w, http.StatusServiceUnavailable, "RUNTIME_UNAVAILABLE", "runtime proxy not configured")
		return
	}
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(io.LimitReader(r.Body, 64<<10))
	}
	if r.Method == http.MethodPost && sub == "warm" && s.Spec.GPUCount > 0 && s.Leases != nil {
		grant, err := s.Leases.Acquire(r.Context(), s.Spec.AppID, "warm-"+s.Spec.AppID, s.Spec.GPUCount)
		if err != nil {
			writeErr(w, http.StatusConflict, "LEASE_REQUIRED", err.Error())
			return
		}
		body, _ = json.Marshal(map[string]any{"leaseId": grant.LeaseID, "gpuCount": grant.GPUCount})
	}
	status, resp, err := s.Runtime.Forward(r.Context(), r.Method, querySub, body)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "RUNTIME_UNAVAILABLE", err.Error())
		return
	}
	if r.Method == http.MethodGet && sub == "logs" {
		var doc map[string]any
		if json.Unmarshal(resp, &doc) == nil {
			if logs, ok := doc["logs"].(string); ok {
				doc["logs"] = SanitizeAndCapLogs(logs)
				resp, _ = json.Marshal(doc)
			}
		} else {
			resp, _ = json.Marshal(map[string]any{"logs": SanitizeAndCapLogs(string(resp))})
		}
	} else if r.Method == http.MethodGet && sub == "events" {
		var doc map[string]any
		if json.Unmarshal(resp, &doc) == nil {
			if items, ok := doc["items"].([]any); ok && len(items) > maxEventsCount {
				doc["items"] = items[:maxEventsCount]
				resp, _ = json.Marshal(doc)
			}
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(resp)
}

func (s *Server) handleTasks(w http.ResponseWriter, r *http.Request) {
	userID := strings.TrimSpace(r.Header.Get("X-User-Id"))
	orgID := strings.TrimSpace(r.Header.Get("X-Organization-Id"))
	projectID := strings.TrimSpace(r.Header.Get("X-Project-Id"))
	if userID == "" || orgID == "" {
		writeErr(w, http.StatusUnauthorized, "UNAUTHENTICATED", "missing identity headers")
		return
	}
	if r.URL.Path == "/api/v1/tasks" && r.Method == http.MethodGet {
		items, err := s.listTasks(r.Context(), orgID, projectID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items})
		return
	}
	if r.URL.Path == "/api/v1/tasks" && r.Method == http.MethodPost {
		if s.IsStopped != nil && s.IsStopped(r.Context()) {
			writeErr(w, http.StatusConflict, "APP_STOPPED", "application is stopped")
			return
		}
		var req struct {
			ProjectID      string         `json:"projectId"`
			IdempotencyKey string         `json:"idempotencyKey"`
			Params         map[string]any `json:"params"`
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, (64<<10)+1))
		var fields map[string]json.RawMessage
		if err != nil || len(raw) > 64<<10 || json.Unmarshal(raw, &fields) != nil || fields == nil || json.Unmarshal(raw, &req) != nil {
			writeErr(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid task payload")
			return
		}
		field := removedBudgetField(fields)
		if key := removedBudgetField(req.Params); field == "" && key != "" {
			field = "params." + key
		}
		if field != "" {
			const code = "unsupported_parameter"
			writeJSON(w, http.StatusBadRequest, map[string]any{"code": code, "errorCode": code, "field": field, "message": "Remove this field and query the operator budget tool."})
			return
		}
		if projectID == "" {
			projectID = strings.TrimSpace(req.ProjectID)
		}
		rec, replayed, err := s.submitTask(r.Context(), "ui", userID, orgID, projectID, strings.TrimSpace(req.IdempotencyKey), req.Params)
		if err != nil {
			if errors.Is(err, ErrIdempotencyConflict) {
				writeErr(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", err.Error())
				return
			}
			writeErr(w, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
			return
		}
		code := http.StatusCreated
		if replayed {
			code = http.StatusOK
		}
		writeJSON(w, code, rec)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/v1/tasks/") && r.Method == http.MethodGet {
		taskID := strings.TrimPrefix(r.URL.Path, "/api/v1/tasks/")
		rec, ok, err := s.getTask(r.Context(), orgID, taskID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
			return
		}
		if !ok {
			writeErr(w, http.StatusNotFound, "NOT_FOUND", "task not found")
			return
		}
		writeJSON(w, http.StatusOK, rec)
		return
	}
	writeErr(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed")
}

func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	var rpc struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      any             `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&rpc); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32700, "message": "invalid json"}})
		return
	}
	switch rpc.Method {
	case "initialize":
		writeJSON(w, http.StatusOK, map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"result": map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": s.Spec.EffectiveServiceName(), "version": s.EffectiveAppVersion()},
			},
		})
	case "tools/list":
		tools := []map[string]any{}
		for _, t := range s.Spec.EffectiveTools() {
			tools = append(tools, map[string]any{"name": t.Name, "description": t.Description, "inputSchema": t.InputSchema})
		}
		writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": map[string]any{"tools": tools}})
	case "tools/call":
		userID := strings.TrimSpace(r.Header.Get("X-User-Id"))
		orgID := strings.TrimSpace(r.Header.Get("X-Organization-Id"))
		if userID == "" || orgID == "" {
			writeJSON(w, http.StatusForbidden, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "error": map[string]any{"code": -32001, "message": "PERMISSION_DENIED"}})
			return
		}
		var call struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		err := json.Unmarshal(rpc.Params, &call)
		if err == nil && s.Spec.Tool.Name != "" && (call.Name == s.Spec.Tool.Name || call.Name == budgetSpec(s.Spec.Tool).Name) {
			if rejectControls(w, rpc.ID, call.Arguments) {
				return
			}
			if call.Name != s.Spec.Tool.Name {
				s.quote(w, r, rpc.ID, call.Arguments)
				return
			}
		}
		if s.IsStopped != nil && s.IsStopped(r.Context()) {
			writeJSON(w, http.StatusConflict, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "error": map[string]any{"code": -32002, "message": "APP_STOPPED"}})
			return
		}
		if err != nil || strings.TrimSpace(s.Spec.Tool.Name) == "" || call.Name != s.Spec.Tool.Name {
			writeJSON(w, http.StatusNotFound, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "error": map[string]any{"code": -32601, "message": "unknown tool"}})
			return
		}
		for _, reqField := range s.Spec.Tool.RequiredFields {
			v, ok := call.Arguments[reqField]
			if !ok || v == nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "error": map[string]any{"code": -32602, "message": reqField + " is required"}})
				return
			}
			if str, isStr := v.(string); isStr && strings.TrimSpace(str) == "" {
				writeJSON(w, http.StatusBadRequest, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "error": map[string]any{"code": -32602, "message": reqField + " is required"}})
				return
			}
			if sl, isSlice := v.([]any); isSlice && len(sl) == 0 {
				writeJSON(w, http.StatusBadRequest, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "error": map[string]any{"code": -32602, "message": reqField + " must be non-empty"}})
				return
			}
		}
		projectID, _ := call.Arguments["project_id"].(string)
		if hdrProj := strings.TrimSpace(r.Header.Get("X-Project-Id")); hdrProj != "" && projectID != "" && hdrProj != projectID {
			writeJSON(w, http.StatusBadRequest, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "error": map[string]any{"code": -32602, "message": "project_scope_mismatch"}})
			return
		}
		idemKey, _ := call.Arguments["idempotency_key"].(string)
		if idemKey == "" {
			idemKey, _ = call.Arguments["request_id"].(string)
		}
		params := cloneWithoutKeys(call.Arguments, "idempotency_key", "request_id")
		rec, _, err := s.submitTask(r.Context(), "mcp", userID, orgID, strings.TrimSpace(projectID), strings.TrimSpace(idemKey), params)
		if err != nil {
			if errors.Is(err, ErrIdempotencyConflict) {
				writeJSON(w, http.StatusConflict, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "error": map[string]any{"code": -32009, "message": "IDEMPOTENCY_CONFLICT"}})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "error": map[string]any{"code": -32603, "message": err.Error()}})
			return
		}
		res := map[string]any{
			"job_id":          rec.TaskID,
			"task_id":         rec.TaskID,
			"state":           rec.Status,
			"status":          rec.Status,
			"stage":           "queued",
			"attempt":         1,
			"operator_app_id": s.Spec.AppID,
			"tool":            s.Spec.Tool.Name,
			"updated_at":      rec.UpdatedAt,
			"created_at":      rec.CreatedAt,
		}
		for k, v := range rec.Result {
			res[k] = v
		}
		writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": res})
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
	}
}

func (s *Server) submitTask(ctx context.Context, source, userID, orgID, projectID, idemKey string, params map[string]any) (TaskRecord, bool, error) {
	digest := computeDigest(params)
	buildRecord := func(seq int64) TaskRecord {
		now := time.Now().UTC().Format(time.RFC3339)
		return TaskRecord{
			TaskID:         s.Spec.AppID + "-" + time.Now().UTC().Format("20060102150405") + "-" + string(rune('a'+int(seq%26))),
			AppID:          s.Spec.AppID,
			Source:         source,
			UserID:         userID,
			OrganizationID: orgID,
			ProjectID:      projectID,
			IdempotencyKey: idemKey,
			ParamsDigest:   digest,
			Status:         "queued",
			Params:         params,
			CreatedAt:      now,
			UpdatedAt:      now,
		}
	}
	if s.Store != nil {
		rec, replayed, err := s.Store.CreateOrReplay(ctx, buildRecord, orgID, projectID, idemKey, digest)
		if err != nil || replayed {
			return rec, replayed, err
		}
		if s.Execute != nil {
			var lease *LeaseGrant
			if s.Spec.GPUCount > 0 && s.Leases != nil {
				g, lErr := s.Leases.Acquire(ctx, s.Spec.AppID, rec.TaskID, s.Spec.GPUCount)
				if lErr == nil {
					lease = &g
					defer func() { _ = s.Leases.Release(ctx, g.LeaseID) }()
				}
			}
			out, execErr := s.Execute(ctx, rec, lease)
			if execErr != nil {
				rec.Status = "failed"
				rec.Result = map[string]any{"error": execErr.Error()}
			} else {
				rec.Status = "succeeded"
				rec.Result = out
			}
			rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			_ = s.Store.Update(ctx, rec)
		}
		return rec, false, nil
	}

	s.mu.Lock()
	if idemKey != "" {
		for _, t := range s.tasks {
			if t.OrganizationID == orgID && t.ProjectID == projectID && t.IdempotencyKey == idemKey {
				if t.ParamsDigest != digest {
					s.mu.Unlock()
					return TaskRecord{}, false, ErrIdempotencyConflict
				}
				s.mu.Unlock()
				return t, true, nil
			}
		}
	}
	s.seq++
	rec := buildRecord(int64(s.seq))
	s.tasks = append(s.tasks, rec)
	idx := len(s.tasks) - 1
	s.mu.Unlock()

	if s.Execute != nil {
		var lease *LeaseGrant
		if s.Spec.GPUCount > 0 && s.Leases != nil {
			g, err := s.Leases.Acquire(ctx, s.Spec.AppID, rec.TaskID, s.Spec.GPUCount)
			if err == nil {
				lease = &g
				defer func() { _ = s.Leases.Release(ctx, g.LeaseID) }()
			}
		}
		out, execErr := s.Execute(ctx, rec, lease)
		s.mu.Lock()
		if execErr != nil {
			rec.Status = "failed"
			rec.Result = map[string]any{"error": execErr.Error()}
		} else {
			rec.Status = "succeeded"
			rec.Result = out
		}
		rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		s.tasks[idx] = rec
		s.mu.Unlock()
	}
	return rec, false, nil
}

func (s *Server) listTasks(ctx context.Context, orgID, projectID string) ([]TaskRecord, error) {
	if s.Store != nil {
		return s.Store.List(ctx, orgID, projectID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]TaskRecord, 0)
	for i := len(s.tasks) - 1; i >= 0; i-- {
		t := s.tasks[i]
		if t.OrganizationID != orgID {
			continue
		}
		if projectID != "" && t.ProjectID != projectID {
			continue
		}
		out = append(out, t)
	}
	return out, nil
}

func (s *Server) getTask(ctx context.Context, orgID, taskID string) (TaskRecord, bool, error) {
	if s.Store != nil {
		return s.Store.Get(ctx, orgID, taskID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.tasks {
		if t.OrganizationID == orgID && t.TaskID == taskID {
			return t, true, nil
		}
	}
	return TaskRecord{}, false, nil
}

type HTTPRuntimeForwarder struct {
	BaseURL   string
	AppID     string
	TokenPath string
	Client    *http.Client
}

func NewDefaultRuntimeForwarder(appID string) *HTTPRuntimeForwarder {
	tokenPath := os.Getenv("OPERATOR_ENGINE_TOKEN_PATH")
	if tokenPath == "" {
		tokenPath = "/var/run/secrets/verdantflare/operator-engine/token"
	}
	return &HTTPRuntimeForwarder{
		BaseURL:   os.Getenv("STATION_RUNTIME_URL"),
		AppID:     appID,
		TokenPath: tokenPath,
		Client:    &http.Client{Timeout: 15 * time.Second},
	}
}

func (f *HTTPRuntimeForwarder) Forward(ctx context.Context, method, subPath string, body []byte) (int, []byte, error) {
	rawTok, err := os.ReadFile(f.TokenPath)
	if err != nil {
		return 0, nil, errors.New("projected sa token unavailable")
	}
	url := strings.TrimRight(f.BaseURL, "/") + "/internal/v1/operator-engine/" + f.AppID + "/" + strings.TrimLeft(subPath, "/")
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(rawTok)))
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	client := f.Client
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, out, err
}

func cloneWithoutKeys(in map[string]any, drop ...string) map[string]any {
	skip := make(map[string]bool, len(drop))
	for _, k := range drop {
		skip[k] = true
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		if !skip[k] {
			out[k] = v
		}
	}
	return out
}

func computeDigest(params map[string]any) string {
	if len(params) == 0 {
		return "empty"
	}
	b, _ := json.Marshal(params)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"code": code, "errorCode": code, "message": msg})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
