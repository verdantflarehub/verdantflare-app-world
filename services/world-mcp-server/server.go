package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/verdantflarehub/verdantflare-app-world/internal/buildinfo"
	"github.com/verdantflarehub/verdantflare-app-world/internal/dashboard"
	"github.com/verdantflarehub/verdantflare-app-world/internal/mcprpc"
	"github.com/verdantflarehub/verdantflare-app-world/internal/strictjson"
	"github.com/verdantflarehub/verdantflare-app-world/internal/world"
)

const maxRequestBytes = 2 << 20

type Server struct {
	store             JobStore
	projects          ProjectClient
	artifacts         ArtifactClient
	worker            *Worker
	assets            *dashboard.Assets
	serviceTokenHash  [32]byte
	serviceToken      string
	freezeSubmissions atomic.Bool
	autoDispatch      bool
	operatorMCPURLs   map[string]string
	stage             *StageControlPlane
	replay            StageReplayExecutor
	replaySched       *ReplayScheduler
	stageOpenWait     time.Duration
}

type ServerConfig struct {
	Store             JobStore
	Projects          ProjectClient
	Artifacts         ArtifactClient
	Worker            *Worker
	Assets            *dashboard.Assets
	ServiceToken      string
	FreezeSubmissions bool
	AutoDispatch      bool
	OperatorMCPURLs   map[string]string
	// Stage is the L1 live-stage control plane; nil makes every stage route
	// fail closed with 503 STAGE_BACKEND_UNAVAILABLE.
	Stage *StageControlPlane
	// StageReplay accepts verified L2 replay plans; nil fails closed.
	StageReplay StageReplayExecutor
	// StageReplayScheduler persists and executes L2 replays (T3.6); nil keeps the legacy submit path.
	StageReplayScheduler *ReplayScheduler
	// StageOpenWait bounds how long world.stage.open waits for streaming.
	StageOpenWait time.Duration
}

type operatorForwardError struct {
	Status        int
	Code          string
	Message       string
	CanonicalTool string
}

func (e *operatorForwardError) Error() string { return e.Code }

func NewServer(cfg ServerConfig) (*Server, error) {
	if len(cfg.ServiceToken) < 32 || strings.ContainsAny(cfg.ServiceToken, " \r\n\t") {
		return nil, errors.New("WORLD_MCP_SERVICE_TOKEN must be >= 32 non-whitespace chars")
	}
	if cfg.Store == nil || cfg.Projects == nil || cfg.Artifacts == nil {
		return nil, errors.New("store, projects, and artifacts clients are required")
	}
	s := &Server{
		store:            cfg.Store,
		projects:         cfg.Projects,
		artifacts:        cfg.Artifacts,
		worker:           cfg.Worker,
		assets:           cfg.Assets,
		serviceTokenHash: sha256.Sum256([]byte("Bearer " + cfg.ServiceToken)),
		serviceToken:     cfg.ServiceToken,
		autoDispatch:     cfg.AutoDispatch,
		operatorMCPURLs:  cfg.OperatorMCPURLs,
		stage:            cfg.Stage,
		replay:           cfg.StageReplay,
		replaySched:      cfg.StageReplayScheduler,
		stageOpenWait:    cfg.StageOpenWait,
	}
	s.freezeSubmissions.Store(cfg.FreezeSubmissions)
	return s, nil
}

func (s *Server) SetFrozen(frozen bool) {
	s.freezeSubmissions.Store(frozen)
}

func validUUID(v string) bool {
	u, err := uuid.Parse(v)
	return err == nil && u.String() == v
}

func validKey(v string) bool {
	return len(v) > 0 && len(v) <= 256 && strings.TrimSpace(v) == v
}

func (s *Server) authenticate(r *http.Request) (Authority, bool) {
	for _, h := range []string{"Authorization", "X-Organization-Id", "X-User-Id", "X-Request-Id"} {
		if len(r.Header.Values(h)) != 1 {
			return Authority{}, false
		}
	}
	actual := sha256.Sum256([]byte(r.Header.Get("Authorization")))
	if subtle.ConstantTimeCompare(actual[:], s.serviceTokenHash[:]) != 1 {
		return Authority{}, false
	}
	auth := Authority{
		UserID:         r.Header.Get("X-User-Id"),
		OrganizationID: r.Header.Get("X-Organization-Id"),
		RequestID:      r.Header.Get("X-Request-Id"),
	}
	if !validUUID(auth.UserID) || !validUUID(auth.OrganizationID) || !validUUID(auth.RequestID) {
		return Authority{}, false
	}
	return auth, true
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, auth Authority, status int, code, msg string) {
	if auth.RequestID != "" {
		w.Header().Set("X-Request-Id", auth.RequestID)
	}
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"code":    code,
			"message": msg,
		},
	})
}

func mapServiceErr(w http.ResponseWriter, auth Authority, err error) {
	var opErr *operatorForwardError
	if errors.As(err, &opErr) {
		if auth.RequestID != "" {
			w.Header().Set("X-Request-Id", auth.RequestID)
		}
		writeJSON(w, opErr.Status, map[string]any{
			"error": map[string]any{
				"code":    opErr.Code,
				"message": opErr.Message,
			},
			"deprecated_alias": true,
			"canonical_tool":   opErr.CanonicalTool,
		})
		return
	}
	switch {
	case errors.Is(err, errForbidden):
		writeError(w, auth, http.StatusForbidden, "FORBIDDEN", "Access denied")
	case errors.Is(err, errNotFound):
		writeError(w, auth, http.StatusNotFound, "NOT_FOUND", "Resource not found")
	case errors.Is(err, errConflict):
		writeError(w, auth, http.StatusConflict, "CONFLICT", "Conflict or idempotency mismatch")
	case errors.Is(err, errInvalid):
		writeError(w, auth, http.StatusBadRequest, "INVALID_ARGUMENT", "Invalid request")
	case err != nil && err.Error() == "JOB_NOT_READY":
		writeError(w, auth, http.StatusConflict, "JOB_NOT_READY", "Job has not succeeded")
	case err != nil && err.Error() == "MIGRATION_FROZEN":
		writeError(w, auth, http.StatusServiceUnavailable, "MIGRATION_FROZEN", "Job submissions are temporarily frozen during migration")
	default:
		writeError(w, auth, http.StatusServiceUnavailable, "DEPENDENCY_UNAVAILABLE", "Service dependency unavailable")
	}
}

type reconstructInput struct {
	ProjectID       string   `json:"project_id"`
	PriorRevisionID string   `json:"prior_revision_id"`
	Route           string   `json:"route"`
	InputFileIDs    []string `json:"input_file_ids"`
	IdempotencyKey  string   `json:"idempotency_key"`
}

func (s *Server) handleReconstruct(ctx context.Context, auth Authority, req reconstructInput) (any, error) {
	if s.freezeSubmissions.Load() {
		return nil, errors.New("MIGRATION_FROZEN")
	}
	if !validUUID(req.ProjectID) || !validUUID(req.PriorRevisionID) || !validKey(req.IdempotencyKey) || len(req.InputFileIDs) == 0 || len(req.InputFileIDs) > 64 {
		return nil, errInvalid
	}
	switch req.Route {
	case "route_a", "route_b", "route_c":
	default:
		return nil, errInvalid
	}
	seen := map[string]bool{}
	for _, id := range req.InputFileIDs {
		if !validUUID(id) || seen[id] {
			return nil, errInvalid
		}
		seen[id] = true
	}
	proj, err := s.projects.Open(ctx, auth, req.ProjectID, req.PriorRevisionID, true)
	if err != nil {
		if errors.Is(err, errForbidden) {
			return nil, errNotFound
		}
		return nil, err
	}
	if !proj.CanWrite {
		return nil, errNotFound
	}
	files := map[string]bool{}
	for _, f := range proj.Manifest.Files {
		files[f.FileID] = true
	}
	for _, id := range req.InputFileIDs {
		if !files[id] {
			return nil, errNotFound
		}
	}
	if opURL, canonicalTool, opAppID := s.resolveOperatorRoute(req.Route); opURL != "" {
		return s.forwardReconstructToOperator(ctx, auth, opURL, canonicalTool, opAppID, req)
	}
	raw, _ := json.Marshal(req)
	sum := sha256.Sum256(raw)
	rec, err := s.store.CreateOrGet(ctx, JobRecord{
		OrganizationID:  auth.OrganizationID,
		AuthorityUserID: auth.UserID,
		ProjectID:       req.ProjectID,
		Route:           req.Route,
		InputFileIDs:    req.InputFileIDs,
		PriorRevisionID: req.PriorRevisionID,
		IdempotencyKey:  req.IdempotencyKey,
		InputDigest:     hex.EncodeToString(sum[:]),
	})
	if err != nil {
		return nil, err
	}
	if s.autoDispatch && s.worker != nil && rec.State == "queued" {
		go func(j JobRecord) {
			timeout := 10 * time.Minute
			if j.Route == "route_b" {
				timeout = 35 * time.Minute
			}
			runCtx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			_ = s.worker.ExecuteJob(runCtx, j)
		}(rec)
	}
	return map[string]any{
		"job_id":     rec.JobID,
		"state":      rec.State,
		"stage":      rec.Stage,
		"attempt":    rec.Attempt,
		"updated_at": rec.UpdatedAt,
	}, nil
}

func (s *Server) resolveOperatorRoute(route string) (mcpURL, canonicalTool, appID string) {
	var envKey string
	switch route {
	case "route_a":
		canonicalTool, appID, envKey = "worldmirror.reconstruct", "world-mirror", "WORLDMIRROR_OPERATOR_MCP_URL"
	case "route_b":
		canonicalTool, appID, envKey = "world3dgs.reconstruct", "world-3dgs", "WORLD3DGS_OPERATOR_MCP_URL"
	case "route_c":
		canonicalTool, appID, envKey = "worlddlss5.enhance", "world-dlss5", "WORLDDLSS5_OPERATOR_MCP_URL"
	default:
		return "", "", ""
	}
	if s.operatorMCPURLs != nil {
		if u := strings.TrimSpace(s.operatorMCPURLs[route]); u != "" {
			return u, canonicalTool, appID
		}
	}
	if u := strings.TrimSpace(os.Getenv(envKey)); u != "" {
		return u, canonicalTool, appID
	}
	return "", "", ""
}

func (s *Server) forwardReconstructToOperator(ctx context.Context, auth Authority, opURL, canonicalTool, opAppID string, req reconstructInput) (any, error) {
	rpcBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      auth.RequestID,
		"method":  "tools/call",
		"params": map[string]any{
			"name": canonicalTool,
			"arguments": map[string]any{
				"project_id":        req.ProjectID,
				"prior_revision_id": req.PriorRevisionID,
				"route":             req.Route,
				"input_file_ids":    req.InputFileIDs,
				"idempotency_key":   req.IdempotencyKey,
			},
		},
	})
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, opURL, bytes.NewReader(rpcBody))
	if err != nil {
		return nil, errDependency
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-User-Id", auth.UserID)
	httpReq.Header.Set("X-Organization-Id", auth.OrganizationID)
	httpReq.Header.Set("X-Project-Id", req.ProjectID)
	httpReq.Header.Set("X-Request-Id", auth.RequestID)

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, errDependency
	}
	defer resp.Body.Close()
	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	var rpcResp struct {
		Result map[string]any `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(respBytes, &rpcResp)
	if resp.StatusCode >= 400 || rpcResp.Error != nil {
		msg := "operator error"
		if rpcResp.Error != nil && rpcResp.Error.Message != "" {
			msg = rpcResp.Error.Message
		}
		code := "DEPENDENCY_UNAVAILABLE"
		status := resp.StatusCode
		if status < 400 {
			status = http.StatusConflict
		}
		if strings.Contains(msg, "APP_STOPPED") {
			code = "APP_STOPPED"
			status = http.StatusConflict
		} else if strings.Contains(msg, "IDEMPOTENCY_CONFLICT") {
			code = "CONFLICT"
			status = http.StatusConflict
		}
		return nil, &operatorForwardError{
			Status:        status,
			Code:          code,
			Message:       msg,
			CanonicalTool: canonicalTool,
		}
	}
	out := make(map[string]any, len(rpcResp.Result)+4)
	for k, v := range rpcResp.Result {
		out[k] = v
	}
	if _, ok := out["job_id"]; !ok {
		if tid, hasTID := out["task_id"]; hasTID {
			out["job_id"] = tid
		}
	}
	out["deprecated_alias"] = true
	out["canonical_tool"] = canonicalTool
	out["operator_app_id"] = opAppID
	return out, nil
}

type jobListInput struct {
	ProjectID string `json:"project_id"`
	Status    string `json:"status"`
	Route     string `json:"route"`
	Query     string `json:"q"`
}

func (s *Server) handleJobList(ctx context.Context, auth Authority, req jobListInput) (any, error) {
	records, err := s.store.List(ctx, auth.OrganizationID)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{"queued": 0, "running": 0, "succeeded": 0, "failed": 0, "cancelled": 0, "stale": 0}
	cutoff := time.Now().UTC().Add(-30 * time.Minute)
	projSet := map[string]bool{}
	projects := []string{}
	items := []map[string]any{}
	wantProject := strings.TrimSpace(req.ProjectID)
	if wantProject == "all" {
		wantProject = ""
	}
	wantStatus := strings.TrimSpace(req.Status)
	if wantStatus == "all" {
		wantStatus = ""
	}
	wantRoute := strings.TrimSpace(req.Route)
	if wantRoute == "all" {
		wantRoute = ""
	}
	q := strings.ToLower(strings.TrimSpace(req.Query))
	for _, rec := range records {
		if !projSet[rec.ProjectID] {
			projSet[rec.ProjectID] = true
			projects = append(projects, rec.ProjectID)
		}
		if wantProject != "" && rec.ProjectID != wantProject {
			continue
		}
		if wantRoute != "" && rec.Route != wantRoute {
			continue
		}
		bucket := rec.State
		if bucket == "acquiring" || bucket == "validating" {
			bucket = "running"
		} else if bucket == "cancelling" {
			bucket = "cancelled"
		}
		counts[bucket]++
		if (bucket == "queued" || bucket == "running") && rec.UpdatedAt.Before(cutoff) {
			counts["stale"]++
		}
		if wantStatus != "" && bucket != wantStatus && rec.State != wantStatus {
			continue
		}
		item := map[string]any{
			"job_id":                rec.JobID,
			"project_id":            rec.ProjectID,
			"route":                 rec.Route,
			"state":                 rec.State,
			"stage":                 rec.Stage,
			"attempt":               rec.Attempt,
			"idempotency_key":       rec.IdempotencyKey,
			"input_digest":          rec.InputDigest,
			"input_count":           len(rec.InputFileIDs),
			"prior_revision_id":     rec.PriorRevisionID,
			"published_revision_id": rec.PublishedRevisionID,
			"updated_at":            rec.UpdatedAt,
			"title":                 rec.IdempotencyKey,
		}
		if len(rec.ResultJSON) > 0 {
			var meta map[string]any
			if json.Unmarshal(rec.ResultJSON, &meta) == nil {
				for _, k := range []string{"title", "engine_version", "created_at", "completed_at", "total_seconds", "peak_vram_mib", "exported_gaussians", "spz_bytes", "spz_path", "spz_sha256", "input_preview", "output_preview", "asset_id", "asset_version_id", "files"} {
					if v, ok := meta[k]; ok && v != nil {
						item[k] = v
					}
				}
			}
		}
		if q != "" {
			hay := strings.ToLower(rec.JobID + " " + rec.ProjectID + " " + rec.IdempotencyKey + " " + rec.Stage + " " + rec.Route)
			if !strings.Contains(hay, q) {
				continue
			}
		}
		items = append(items, item)
	}
	return map[string]any{
		"items":    items,
		"total":    len(items),
		"counts":   counts,
		"projects": projects,
	}, nil
}

type candidateFile struct {
	Path       string     `json:"path"`
	Role       string     `json:"role"`
	ContentRef ContentRef `json:"content_ref"`
	Size       int64      `json:"size"`
	SHA256     string     `json:"sha256"`
}

type candidatePayload struct {
	Schema  string          `json:"schema_version"`
	Purpose string          `json:"purpose"`
	Files   []candidateFile `json:"files"`
	Audit  struct {
		SPZ       bool `json:"spz_decodable"`
		Geometry  bool `json:"glb_geometry"`
		Materials bool `json:"glb_materials"`
		UV0       bool `json:"uv0"`
		UV1       bool `json:"uv1"`
		Cameras   bool `json:"camera_registration"`
	} `json:"audit"`
}

func (s *Server) handleJobAction(ctx context.Context, auth Authority, action, jobID, expectedRev, publishKey string) (any, error) {
	if !validUUID(jobID) {
		return nil, errInvalid
	}
	if action == "publish" && (!validUUID(expectedRev) || !validKey(publishKey)) {
		return nil, errInvalid
	}
	rec, err := s.store.Get(ctx, auth.OrganizationID, jobID)
	if err != nil {
		return nil, err
	}
	requireWrite := action == "cancel" || action == "publish"
	proj, err := s.projects.Open(ctx, auth, rec.ProjectID, rec.PriorRevisionID, requireWrite)
	if err != nil {
		if errors.Is(err, errForbidden) {
			return nil, errNotFound
		}
		return nil, err
	}
	if requireWrite && !proj.CanWrite {
		return nil, errNotFound
	}
	switch action {
	case "status":
		return map[string]any{
			"job_id":                rec.JobID,
			"state":                 rec.State,
			"stage":                 rec.Stage,
			"attempt":               rec.Attempt,
			"updated_at":            rec.UpdatedAt,
			"published_revision_id": rec.PublishedRevisionID,
		}, nil
	case "cancel":
		updated, err := s.store.Cancel(ctx, auth.OrganizationID, jobID)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"job_id":     updated.JobID,
			"state":      updated.State,
			"stage":      updated.Stage,
			"attempt":    updated.Attempt,
			"updated_at": updated.UpdatedAt,
		}, nil
	case "result":
		if rec.State != "succeeded" {
			return nil, errors.New("JOB_NOT_READY")
		}
		return map[string]any{
			"job_id":       rec.JobID,
			"route":        rec.Route,
			"input_digest": rec.InputDigest,
			"result":       rec.ResultJSON,
		}, nil
	case "publish":
		if rec.State != "succeeded" {
			return nil, errors.New("JOB_NOT_READY")
		}
		reserved, err := s.store.ReservePublish(ctx, auth.OrganizationID, jobID, publishKey, expectedRev)
		if err != nil {
			return nil, err
		}
		if reserved.PublishedRevisionID != "" {
			return map[string]any{
				"job_id":                reserved.JobID,
				"state":                 reserved.State,
				"stage":                 reserved.Stage,
				"attempt":               reserved.Attempt,
				"updated_at":            reserved.UpdatedAt,
				"published_revision_id": reserved.PublishedRevisionID,
			}, nil
		}
		if proj.HeadRevisionID != "" && proj.HeadRevisionID != expectedRev {
			return nil, errConflict
		}
		var cand candidatePayload
		if json.Unmarshal(reserved.ResultJSON, &cand) != nil || cand.Schema != "1.2" || len(cand.Files) == 0 || len(cand.Files) > 32 {
			return nil, errInvalid
		}
		switch reserved.Route {
		case "route_a":
			if !cand.Audit.SPZ {
				return nil, errInvalid
			}
		case "route_b":
			if !cand.Audit.SPZ || !cand.Audit.Geometry || !cand.Audit.Materials || !cand.Audit.UV0 || !cand.Audit.UV1 || !cand.Audit.Cameras {
				return nil, errInvalid
			}
		case "route_c":
			if len(cand.Files) == 0 || !strings.EqualFold(strings.TrimSpace(cand.Purpose), "display_only") {
				return nil, errInvalid
			}
			for _, f := range cand.Files {
				r := strings.ToLower(strings.TrimSpace(f.Role))
				if r == "geometry" || r == "world_splat" || r == "splat" {
					return nil, errInvalid
				}
			}
		default:
			if !cand.Audit.SPZ {
				return nil, errInvalid
			}
		}
		// Use frozen job authority when verifying candidate artifacts & committing (design §7.1).
		frozenAuth := Authority{
			UserID:         reserved.AuthorityUserID,
			OrganizationID: reserved.OrganizationID,
			RequestID:      auth.RequestID,
		}
		if !validUUID(frozenAuth.UserID) {
			frozenAuth.UserID = auth.UserID
		}
		existingByPath := map[string]string{}
		for _, pf := range proj.Manifest.Files {
			existingByPath[strings.ToLower(pf.Path)] = pf.FileID
		}
		upserts := make([]map[string]any, 0, len(cand.Files))
		for _, f := range cand.Files {
			if !f.ContentRef.Valid() || f.Size <= 0 || len(f.SHA256) != 64 || strings.TrimSpace(f.Path) == "" || strings.TrimSpace(f.Role) == "" {
				return nil, errInvalid
			}
			ext := strings.ToLower(path.Ext(f.Path))
			switch ext {
			case ".spz", ".glb", ".json", ".gltf", ".png", ".jpg":
			default:
				return nil, errInvalid
			}
			meta, err := s.artifacts.GetMetadata(ctx, frozenAuth, f.ContentRef, "", "")
			if err != nil {
				return nil, err
			}
			if meta.Size != f.Size || meta.SHA256 != f.SHA256 {
				return nil, errInvalid
			}
			h := sha256.New()
			n, err := s.artifacts.DownloadContent(ctx, frozenAuth, f.ContentRef, "", "", h, f.Size)
			if err != nil {
				return nil, err
			}
			if n != f.Size || hex.EncodeToString(h.Sum(nil)) != f.SHA256 {
				return nil, errInvalid
			}
			entry := map[string]any{
				"path": f.Path,
				"role": f.Role,
				"content_ref": map[string]any{
					"store_id":    f.ContentRef.StoreID,
					"artifact_id": f.ContentRef.ArtifactID,
					"version_id":  f.ContentRef.VersionID,
				},
			}
			if existID, ok := existingByPath[strings.ToLower(f.Path)]; ok && validUUID(existID) {
				entry["file_id"] = existID
			}
			upserts = append(upserts, entry)
		}
		commitResp, err := s.projects.Commit(ctx, frozenAuth, map[string]any{
			"project_id":           reserved.ProjectID,
			"expected_revision_id": expectedRev,
			"commit_id":            reserved.JobID,
			"changes": map[string]any{
				"upsert_files": upserts,
			},
		})
		if err != nil {
			if errors.Is(err, errForbidden) {
				return nil, errNotFound
			}
			return nil, err
		}
		if commitResp.ProjectID != reserved.ProjectID || !validUUID(commitResp.RevisionID) {
			return nil, errDependency
		}
		done, err := s.store.MarkPublished(ctx, reserved.JobID, commitResp.RevisionID)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"job_id":                done.JobID,
			"state":                 done.State,
			"stage":                 done.Stage,
			"attempt":               done.Attempt,
			"updated_at":            done.UpdatedAt,
			"published_revision_id": done.PublishedRevisionID,
		}, nil
	default:
		return nil, errInvalid
	}
}

func (s *Server) apiHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, ok := s.authenticate(r)
		if !ok {
			writeError(w, auth, http.StatusForbidden, "FORBIDDEN", "Forbidden")
			return
		}
		w.Header().Set("X-Request-Id", auth.RequestID)
		p := r.URL.Path
		if strings.HasPrefix(p, "/api/v1/world/") {
			p = "/internal/v1/world/" + strings.TrimPrefix(p, "/api/v1/world/")
		}
		if strings.HasPrefix(p, stageRoutePrefix) {
			s.serveStageHTTP(w, r, auth, strings.TrimPrefix(p, stageRoutePrefix))
			return
		}
		if p == "/internal/v1/world/models/status" && (r.Method == http.MethodGet || r.Method == http.MethodPost) {
			writeJSON(w, http.StatusOK, s.worker.ModelsStatus(r.Context()))
			return
		}
		mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if r.Method != http.MethodPost || r.URL.RawQuery != "" || err != nil || mt != "application/json" || r.Header.Get("Content-Encoding") != "" {
			writeError(w, auth, http.StatusBadRequest, "INVALID_ARGUMENT", "Invalid request")
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes+1))
		if err != nil || len(raw) > maxRequestBytes {
			writeError(w, auth, http.StatusBadRequest, "INVALID_ARGUMENT", "Payload too large")
			return
		}
		decode := func(dst any) bool {
			if strictjson.Decode(bytes.NewReader(raw), maxRequestBytes, dst) != nil {
				writeError(w, auth, http.StatusBadRequest, "INVALID_ARGUMENT", "Malformed JSON")
				return false
			}
			return true
		}
		var out any
		switch p {
		case "/internal/v1/world/reconstruct":
			var req reconstructInput
			if !decode(&req) {
				return
			}
			out, err = s.handleReconstruct(r.Context(), auth, req)
		case "/internal/v1/world/job/list":
			var req jobListInput
			if !decode(&req) {
				return
			}
			out, err = s.handleJobList(r.Context(), auth, req)
		case "/internal/v1/world/job/cleanup":
			var req struct {
				ProjectID      string `json:"project_id"`
				CleanStale     bool   `json:"clean_stale"`
				CleanFailed    bool   `json:"clean_failed"`
				CleanCancelled bool   `json:"clean_cancelled"`
			}
			if !decode(&req) {
				return
			}
			n, cErr := s.store.Cleanup(r.Context(), auth.OrganizationID, req.ProjectID, req.CleanStale, req.CleanFailed, req.CleanCancelled)
			out, err = map[string]any{"deleted": n}, cErr
		case "/internal/v1/world/job/delete":
			var req struct {
				JobID string `json:"job_id"`
			}
			if !decode(&req) {
				return
			}
			if !validUUID(req.JobID) {
				err = errInvalid
			} else {
				err = s.store.Delete(r.Context(), auth.OrganizationID, req.JobID)
				out = map[string]any{"deleted": 1, "job_id": req.JobID}
			}
		case "/internal/v1/world/job/status", "/internal/v1/world/job/cancel", "/internal/v1/world/job/result":
			var req struct {
				JobID string `json:"job_id"`
			}
			if !decode(&req) {
				return
			}
			action := strings.TrimPrefix(p, "/internal/v1/world/job/")
			out, err = s.handleJobAction(r.Context(), auth, action, req.JobID, "", "")
		case "/internal/v1/world/publish":
			var req struct {
				JobID              string `json:"job_id"`
				ExpectedRevisionID string `json:"expected_revision_id"`
				IdempotencyKey     string `json:"idempotency_key"`
			}
			if !decode(&req) {
				return
			}
			out, err = s.handleJobAction(r.Context(), auth, "publish", req.JobID, req.ExpectedRevisionID, req.IdempotencyKey)
		default:
			writeError(w, auth, http.StatusNotFound, "NOT_FOUND", "Unknown route")
			return
		}
		if err != nil {
			mapServiceErr(w, auth, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	})
}

func (s *Server) BusinessHandler(health http.Handler) (http.Handler, error) {
	mux := http.NewServeMux()
	api := s.apiHandler()
	mux.Handle("/internal/v1/world/", api)
	mux.Handle("/api/v1/world/", api)
	if s.assets != nil {
		assetHandler, err := s.assets.Handler(s.serviceToken)
		if err != nil {
			return nil, err
		}
		mux.Handle("/internal/dashboard/", assetHandler)
	}
	if health != nil {
		mux.Handle("GET /healthz", health)
	}
	return mux, nil
}

type captureWriter struct {
	headers http.Header
	status  int
	body    bytes.Buffer
}

func (c *captureWriter) Header() http.Header         { return c.headers }
func (c *captureWriter) WriteHeader(code int)        { c.status = code }
func (c *captureWriter) Write(p []byte) (int, error) { return c.body.Write(p) }

func (s *Server) MCPHandler() http.Handler {
	api := s.apiHandler()
	tools := world.WorldMCPTools()
	routes := map[string]string{
		"world.reconstruct": "/internal/v1/world/reconstruct",
		"world.job_status":  "/internal/v1/world/job/status",
		"world.job_cancel":  "/internal/v1/world/job/cancel",
		"world.job_result":  "/internal/v1/world/job/result",
		"world.publish":     "/internal/v1/world/publish",
	}
	// Explicit stage routes: world.stage.enhancer.set has three dots and is
	// mapped to /internal/v1/world/stage/enhancer/set verbatim.
	for name, route := range world.StageToolRoutes {
		routes[name] = route
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		var empty mcprpc.Request
		auth, ok := s.authenticate(r)
		if !ok {
			mcprpc.Reject(w, r, empty, http.StatusForbidden, -32000, "Forbidden")
			return
		}
		mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if r.Method != http.MethodPost || r.URL.RawQuery != "" || mt != "application/json" || err != nil || r.Header.Get("Content-Encoding") != "" {
			mcprpc.Reject(w, r, empty, http.StatusBadRequest, -32600, "Invalid request")
			return
		}
		req, err := mcprpc.Decode(r.Body)
		if err != nil {
			mcprpc.Reject(w, r, empty, http.StatusBadRequest, -32700, "Invalid JSON-RPC request")
			return
		}
		w.Header().Set("X-Request-Id", auth.RequestID)
		if mcprpc.Common(w, req, "verdantflare-world-mcp", buildinfo.Version) {
			return
		}
		switch req.Method {
		case "tools/list":
			if len(req.ID) == 0 {
				mcprpc.Reject(w, r, req, http.StatusBadRequest, -32600, "Request ID required")
				return
			}
			mcprpc.Result(w, req, map[string]any{"tools": tools})
		case "tools/call":
			name, _, args, err := req.Call()
			if err != nil {
				mcprpc.Reject(w, r, req, http.StatusBadRequest, -32602, "Invalid tool parameters")
				return
			}
			targetPath, ok := routes[name]
			if !ok {
				mcprpc.Reject(w, r, req, http.StatusNotFound, -32601, "Unknown tool")
				return
			}
			inner := r.Clone(r.Context())
			inner.URL.Path = targetPath
			inner.Body = io.NopCloser(bytes.NewReader(args))
			inner.ContentLength = int64(len(args))
			capW := &captureWriter{headers: make(http.Header), status: http.StatusOK}
			api.ServeHTTP(capW, inner)
			data := json.RawMessage(capW.body.Bytes())
			if !json.Valid(data) {
				mcprpc.Reject(w, r, req, http.StatusServiceUnavailable, -32603, "Service response unavailable")
				return
			}
			if capW.status >= 400 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(capW.status)
			}
			mcprpc.Result(w, req, map[string]any{
				"content":           []map[string]string{{"type": "text", "text": capW.body.String()}},
				"structuredContent": data,
				"isError":           capW.status >= 400,
			})
		default:
			mcprpc.Reject(w, r, req, http.StatusNotFound, -32601, "Method not found")
		}
	})
}
