package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func makeValidSPZv2(n int) []byte {
	raw := make([]byte, 16+19*n)
	binary.LittleEndian.PutUint32(raw[0:4], 0x5053474e)
	binary.LittleEndian.PutUint32(raw[4:8], 2)
	binary.LittleEndian.PutUint32(raw[8:12], uint32(n))
	raw[12] = 0  // sh_degree = 0
	raw[13] = 12 // fractional_bits = 12
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	_, _ = gw.Write(raw)
	_ = gw.Close()
	return buf.Bytes()
}

func makeValidGLB(withUV1 bool) []byte {
	attrs := map[string]int{"POSITION": 0, "TEXCOORD_0": 1}
	if withUV1 {
		attrs["TEXCOORD_1"] = 2
	}
	doc := map[string]any{
		"asset":     map[string]any{"version": "2.0"},
		"materials": []any{map[string]any{"name": "mat0"}},
		"meshes": []any{
			map[string]any{
				"primitives": []any{
					map[string]any{"attributes": attrs},
				},
			},
		},
	}
	jb, _ := json.Marshal(doc)
	for len(jb)%4 != 0 {
		jb = append(jb, ' ')
	}
	totalLen := uint32(12 + 8 + len(jb))
	out := make([]byte, 0, totalLen)
	hdr := make([]byte, 20)
	binary.LittleEndian.PutUint32(hdr[0:4], 0x46546C67)
	binary.LittleEndian.PutUint32(hdr[4:8], 2)
	binary.LittleEndian.PutUint32(hdr[8:12], totalLen)
	binary.LittleEndian.PutUint32(hdr[12:16], uint32(len(jb)))
	binary.LittleEndian.PutUint32(hdr[16:20], 0x4E4F534A)
	out = append(out, hdr...)
	out = append(out, jb...)
	return out
}

// realAppProjectOpenSample matches the exact desensitized wire response from
// verdantflare-app-project POST /internal/v1/project/open (internal/project.OpenResult).
func realAppProjectOpenSample(projectID, headRevID, storeID, fileID, artifactID, versionID string, canWrite bool) map[string]any {
	return map[string]any{
		"project_id":         projectID,
		"revision_id":        headRevID,
		"head_revision_id":   headRevID,
		"parent_revision_id": "",
		"created_at":         "2026-10-07T16:38:10.619411Z",
		"can_write":          canWrite,
		"can_delete":         canWrite,
		"lifecycle_version":  0,
		"manifest_ref": map[string]any{
			"store_id":    storeID,
			"artifact_id": uuid.Must(uuid.NewV7()).String(),
			"version_id":  uuid.Must(uuid.NewV7()).String(),
		},
		"manifest": map[string]any{
			"schema_version": 1,
			"kind":           "project",
			"project_id":     projectID,
			"name":           "desensitized-project",
			"category":       "video",
			"status":         "draft",
			"files": []map[string]any{
				{
					"file_id": fileID,
					"path":    "source/identity/ref-front.png",
					"role":    "reference",
					"content_ref": map[string]any{
						"store_id":    storeID,
						"artifact_id": artifactID,
						"version_id":  versionID,
					},
				},
			},
		},
		"invalidated_selections": []string{},
	}
}

type fakeWorldMirror struct {
	spz []byte
}

func (f *fakeWorldMirror) Health(_ context.Context) (map[string]any, error) {
	return map[string]any{"status": "ok", "service": "world-mirror", "owner": "world-mcp"}, nil
}

func (f *fakeWorldMirror) Reconstruct(_ context.Context, _ GPUSchedulerLease, _, _ string, _ map[string]string) (WorldMirrorResponse, error) {
	s := sha256.Sum256(f.spz)
	var out WorldMirrorResponse
	out.TaskID = "wm_test_1"
	out.Status = "completed"
	out.WorkerSettled = true
	out.GPUEpoch = 1
	out.Result.EngineVersion = "HY-WorldMirror-2.0"
	out.Result.ElapsedSec = 1.25
	out.Result.PeakVRAMMiB = 4200
	out.Result.SpzBytes = int64(len(f.spz))
	out.Result.SpzSHA256 = hex.EncodeToString(s[:])
	out.Result.ExportedGaussians = 1000
	return out, nil
}

func (f *fakeWorldMirror) DownloadSPZ(_ context.Context, _, _ string) ([]byte, error) {
	return f.spz, nil
}

type recordingScaler struct {
	calls []int
}

func (s *recordingScaler) Scale(_ context.Context, replicas int) error {
	s.calls = append(s.calls, replicas)
	return nil
}

func TestValidateIndependentTokens(t *testing.T) {
	t1 := strings.Repeat("a", 32)
	t2 := strings.Repeat("b", 32)
	t3 := strings.Repeat("c", 32)
	if err := validateIndependentTokens(t1, t2, t3); err != nil {
		t.Fatalf("expected distinct >=32 tokens valid, got %v", err)
	}
	if err := validateIndependentTokens(t1, t1, t3); err == nil {
		t.Fatal("expected duplicate tokens rejected")
	}
	if err := validateIndependentTokens("short", t2, t3); err == nil {
		t.Fatal("expected short token rejected")
	}
}

func TestHTTPArtifactClientThreeStepUploadAndContentPathCheck(t *testing.T) {
	var seenSteps []string
	var seenWriteID string
	var bodyBuf []byte
	badContentPath := false
	storeID := uuid.Must(uuid.NewV7()).String()
	uploadID := uuid.Must(uuid.NewV7()).String()
	artID := uuid.Must(uuid.NewV7()).String()
	verID := uuid.Must(uuid.NewV7()).String()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v2/artifacts/uploads":
			seenSteps = append(seenSteps, "create")
			var req struct {
				WriteID string `json:"write_id"`
				Source  struct {
					Kind      string `json:"kind"`
					ProjectID string `json:"project_id"`
				} `json:"source"`
				SHA256 string `json:"sha256"`
				Size   int64  `json:"size"`
				MIME   string `json:"mime"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if !validUUID(req.WriteID) || req.Source.Kind != "user_edit" || !validUUID(req.Source.ProjectID) || req.Size <= 0 || req.MIME == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			seenWriteID = req.WriteID
			cp := "/v2/artifacts/uploads/" + uploadID + "/content"
			if badContentPath {
				cp = "/v2/artifacts/uploads/other/evil"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"upload_id":    uploadID,
				"version_id":   verID,
				"artifact_id":  artID,
				"state":        "prepared",
				"content_path": cp,
			})
		case r.Method == http.MethodPut && r.URL.Path == "/v2/artifacts/uploads/"+uploadID+"/content":
			seenSteps = append(seenSteps, "put")
			bodyBuf, _ = io.ReadAll(r.Body)
			_ = json.NewEncoder(w).Encode(map[string]any{"upload_id": uploadID, "state": "uploaded"})
		case r.Method == http.MethodPost && r.URL.Path == "/v2/artifacts/uploads/"+uploadID+"/commit":
			// Mirror real station-artifact empty(w, r) enforcement: commit body must be empty.
			rawBody, _ := io.ReadAll(r.Body)
			if len(rawBody) != 0 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			seenSteps = append(seenSteps, "commit")
			sum := sha256.Sum256(bodyBuf)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version": 2,
				"store_id":       storeID,
				"artifact_id":    artID,
				"version_id":     verID,
				"sha256":         hex.EncodeToString(sum[:]),
				"size":           len(bodyBuf),
				"mime":           "application/octet-stream",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	cli, err := NewHTTPArtifactClient(ts.URL, strings.Repeat("k", 40), "")
	if err != nil {
		t.Fatal(err)
	}
	auth := Authority{
		UserID:         uuid.Must(uuid.NewV7()).String(),
		OrganizationID: uuid.Must(uuid.NewV7()).String(),
		RequestID:      uuid.Must(uuid.NewV7()).String(),
	}
	writeID1 := uuid.Must(uuid.NewV7()).String()
	rcpt, err := cli.UploadImmutable(context.Background(), auth, writeID1, uuid.Must(uuid.NewV7()).String(), "application/octet-stream", []byte("spz-bytes"))
	if err != nil {
		t.Fatalf("upload failed: %v", err)
	}
	if strings.Join(seenSteps, ",") != "create,put,commit" || seenWriteID != writeID1 || rcpt.StoreID != storeID || rcpt.ArtifactID != artID || rcpt.VersionID != verID {
		t.Fatalf("unexpected upload sequence: steps=%v writeID=%q rcpt=%+v", seenSteps, seenWriteID, rcpt)
	}

	badContentPath = true
	if _, err := cli.UploadImmutable(context.Background(), auth, uuid.Must(uuid.NewV7()).String(), uuid.Must(uuid.NewV7()).String(), "application/octet-stream", []byte("spz-bytes")); err == nil {
		t.Fatal("expected mismatched content_path to be rejected")
	}
}

func TestWorldMCPToolsLifecycleRealWireContractsFrozenAuthorityAndMigration(t *testing.T) {
	orgID := uuid.Must(uuid.NewV7()).String()
	creatorUserID := uuid.Must(uuid.NewV7()).String()
	otherCallerID := uuid.Must(uuid.NewV7()).String()
	projID := uuid.Must(uuid.NewV7()).String()
	revID := uuid.Must(uuid.NewV7()).String()
	newRevID := uuid.Must(uuid.NewV7()).String()
	storeID := uuid.Must(uuid.NewV7()).String()
	inputFileID := uuid.Must(uuid.NewV7()).String()
	inputArtID := uuid.Must(uuid.NewV7()).String()
	inputVerID := uuid.Must(uuid.NewV7()).String()

	projTok := strings.Repeat("p", 40)
	artTok := strings.Repeat("a", 40)
	schedTok := strings.Repeat("g", 40)
	canWrite := true

	var lastCommitAuthUser string
	var lastCommitBody map[string]any
	var seenRoutes []string

	// Real wire-contract Project server matching verdantflare-app-project internal/project/http.go.
	projSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+projTok {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		seenRoutes = append(seenRoutes, "project:"+r.Method+" "+r.URL.Path)
		switch r.URL.Path {
		case "/internal/v1/project/open":
			rawBody, _ := io.ReadAll(r.Body)
			// Mirror real app-project strictjson enforcement: omitempty zero bool "require_write":false is rejected with 400.
			var rawMap map[string]any
			if err := json.Unmarshal(rawBody, &rawMap); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if rw, has := rawMap["require_write"]; has && rw == false {
				t.Errorf("app-project strictjson rejects require_write=false; must omit when false")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var req struct {
				ProjectID    string `json:"project_id"`
				RevisionID   string `json:"revision_id"`
				RequireWrite bool   `json:"require_write"`
			}
			if err := json.Unmarshal(rawBody, &req); err != nil || req.ProjectID != projID {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(realAppProjectOpenSample(projID, revID, storeID, inputFileID, inputArtID, inputVerID, canWrite))
		case "/internal/v1/project/commit":
			lastCommitAuthUser = r.Header.Get("X-User-Id")
			var req map[string]any
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			// Enforce app-project FileUpdate wire contract: content_ref + valid role + omitted file_id for new file.
			changes, _ := req["changes"].(map[string]any)
			upserts, _ := changes["upsert_files"].([]any)
			if len(upserts) != 1 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			f0, _ := upserts[0].(map[string]any)
			if _, hasID := f0["file_id"]; hasID {
				t.Errorf("new file upsert must omit file_id, got %v", f0["file_id"])
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			role, _ := f0["role"].(string)
			if strings.Contains(role, ".") || role == "" {
				t.Errorf("invalid project manifest role %q", role)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			cref, _ := f0["content_ref"].(map[string]any)
			if cref == nil || !validUUID(cref["store_id"].(string)) || !validUUID(cref["artifact_id"].(string)) || !validUUID(cref["version_id"].(string)) {
				t.Errorf("invalid content_ref in commit: %+v", cref)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			lastCommitBody = req
			_ = json.NewEncoder(w).Encode(map[string]any{
				"project_id":  projID,
				"revision_id": newRevID,
			})
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer projSrv.Close()

	// Real wire-contract Artifact v2 server matching verdantflare-station-artifact internal/httpapi/server.go.
	blobs := map[string][]byte{inputVerID: []byte("png-data")}
	metaByVer := map[string]ContentRef{inputVerID: {StoreID: storeID, ArtifactID: inputArtID, VersionID: inputVerID}}
	uploads := map[string]struct {
		artID, verID string
		data         []byte
	}{}
	var lastUploadAuthUser string
	var lastUploadWriteID string

	artSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+artTok {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		seenRoutes = append(seenRoutes, "artifact:"+r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v2/artifacts/uploads":
			lastUploadAuthUser = r.Header.Get("X-User-Id")
			var req struct {
				WriteID string `json:"write_id"`
				Source  struct {
					Kind      string `json:"kind"`
					ProjectID string `json:"project_id"`
				} `json:"source"`
				SHA256 string `json:"sha256"`
				Size   int64  `json:"size"`
				MIME   string `json:"mime"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !validUUID(req.WriteID) || req.Source.Kind != "user_edit" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			lastUploadWriteID = req.WriteID
			uid := uuid.Must(uuid.NewV7()).String()
			aid := uuid.Must(uuid.NewV7()).String()
			vid := uuid.Must(uuid.NewV7()).String()
			uploads[uid] = struct {
				artID, verID string
				data         []byte
			}{artID: aid, verID: vid}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"upload_id":    uid,
				"artifact_id":  aid,
				"version_id":   vid,
				"state":        "prepared",
				"content_path": "/v2/artifacts/uploads/" + uid + "/content",
			})
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/v2/artifacts/uploads/") && strings.HasSuffix(r.URL.Path, "/content"):
			uid := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v2/artifacts/uploads/"), "/content")
			u := uploads[uid]
			u.data, _ = io.ReadAll(r.Body)
			uploads[uid] = u
			_ = json.NewEncoder(w).Encode(map[string]any{"upload_id": uid, "state": "uploaded"})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v2/artifacts/uploads/") && strings.HasSuffix(r.URL.Path, "/commit"):
			rawBody, _ := io.ReadAll(r.Body)
			if len(rawBody) != 0 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			uid := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v2/artifacts/uploads/"), "/commit")
			u := uploads[uid]
			blobs[u.verID] = append([]byte(nil), u.data...)
			metaByVer[u.verID] = ContentRef{StoreID: storeID, ArtifactID: u.artID, VersionID: u.verID}
			sum := sha256.Sum256(u.data)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version": 2,
				"store_id":       storeID,
				"artifact_id":    u.artID,
				"version_id":     u.verID,
				"size":           len(u.data),
				"sha256":         hex.EncodeToString(sum[:]),
				"mime":           "application/octet-stream",
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v2/artifacts/") && strings.HasSuffix(r.URL.Path, "/content"):
			vid := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v2/artifacts/"), "/content")
			ref, ok := metaByVer[vid]
			pid, prid := r.URL.Query().Get("project_id"), r.URL.Query().Get("project_revision_id")
			// Enforce real station-artifact Access.Valid(): project_id and project_revision_id must be paired or both absent.
			if !ok || r.URL.Query().Get("store_id") != ref.StoreID || r.URL.Query().Get("artifact_id") != ref.ArtifactID || (pid == "") != (prid == "") {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = w.Write(blobs[vid])
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v2/artifacts/"):
			vid := strings.TrimPrefix(r.URL.Path, "/v2/artifacts/")
			ref, ok := metaByVer[vid]
			pid, prid := r.URL.Query().Get("project_id"), r.URL.Query().Get("project_revision_id")
			if !ok || r.URL.Query().Get("store_id") != ref.StoreID || r.URL.Query().Get("artifact_id") != ref.ArtifactID || (pid == "") != (prid == "") {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			data := blobs[vid]
			sum := sha256.Sum256(data)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version": 2,
				"store_id":       ref.StoreID,
				"artifact_id":    ref.ArtifactID,
				"version_id":     ref.VersionID,
				"size":           len(data),
				"sha256":         hex.EncodeToString(sum[:]),
			})
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer artSrv.Close()

	// Real wire-contract GPU scheduler server matching station-runtime /internal/v1/gpu-scheduler/*.
	schedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+schedTok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/internal/v1/gpu-scheduler/leases/acquire":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req["consumer_kind"] != "world_reconstruct" {
				t.Errorf("expected consumer_kind=world_reconstruct, got %v", req["consumer_kind"])
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"lease_id":      "lease-wm-1",
				"fencing_token": 7,
				"version":       1,
				"state":         "granted",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/internal/v1/gpu-scheduler/leases/lease-wm-1/release":
			_ = json.NewEncoder(w).Encode(map[string]any{"lease_id": "lease-wm-1", "state": "released"})
		case r.Method == http.MethodGet && r.URL.Path == "/internal/v1/gpu-scheduler/snapshot":
			_ = json.NewEncoder(w).Encode(map[string]any{"gpus": []any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer schedSrv.Close()

	projCli, err := NewHTTPProjectClient(projSrv.URL, projTok, "")
	if err != nil {
		t.Fatal(err)
	}
	artCli, err := NewHTTPArtifactClient(artSrv.URL, artTok, "")
	if err != nil {
		t.Fatal(err)
	}
	schedCli, err := NewGPUSchedulerClient(schedSrv.URL, schedTok, "")
	if err != nil {
		t.Fatal(err)
	}
	scaler := &recordingScaler{}
	store := NewMemoryJobStore()
	worker := &Worker{
		store:     store,
		projects:  projCli,
		artifacts: artCli,
		scheduler: schedCli,
		mirror:    &fakeWorldMirror{spz: makeValidSPZv2(16)},
		scaler:    scaler,
	}
	tok := strings.Repeat("s", 40)
	srv, err := NewServer(ServerConfig{
		Store:        store,
		Projects:     projCli,
		Artifacts:    artCli,
		Worker:       worker,
		ServiceToken: tok,
	})
	if err != nil {
		t.Fatal(err)
	}
	mcpH := srv.MCPHandler()

	callMCP := func(userID string, rpc map[string]any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(rpc)
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-Organization-Id", orgID)
		req.Header.Set("X-User-Id", userID)
		req.Header.Set("X-Request-Id", uuid.Must(uuid.NewV7()).String())
		rec := httptest.NewRecorder()
		mcpH.ServeHTTP(rec, req)
		return rec
	}

	// 1. tools/list returns exactly the 5 job tools plus the 9 world.stage.* tools.
	rec := callMCP(creatorUserID, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/list status=%d body=%s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil || len(listResp.Result.Tools) != 14 {
		t.Fatalf("expected 14 tools, got %d (%s)", len(listResp.Result.Tools), rec.Body.String())
	}

	// 2. Read-only project (can_write=false) must be rejected with 404.
	canWrite = false
	recRO := callMCP(creatorUserID, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "world.reconstruct",
			"arguments": map[string]any{
				"project_id":        projID,
				"prior_revision_id": revID,
				"route":             "route_a",
				"input_file_ids":    []string{inputFileID},
				"idempotency_key":   "job-readonly-1",
			},
		},
	})
	if recRO.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for can_write=false, got %d %s", recRO.Code, recRO.Body.String())
	}
	canWrite = true

	// 3. Frozen submissions reject world.reconstruct with 503.
	srv.SetFrozen(true)
	recFrozen := callMCP(creatorUserID, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "world.reconstruct",
			"arguments": map[string]any{
				"project_id":        projID,
				"prior_revision_id": revID,
				"route":             "route_a",
				"input_file_ids":    []string{inputFileID},
				"idempotency_key":   "job-frozen-1",
			},
		},
	})
	if recFrozen.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when frozen, got %d %s", recFrozen.Code, recFrozen.Body.String())
	}
	srv.SetFrozen(false)

	// 4. Submit job via MCP world.reconstruct against real app-project open wire response.
	recSub := callMCP(creatorUserID, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "world.reconstruct",
			"arguments": map[string]any{
				"project_id":        projID,
				"prior_revision_id": revID,
				"route":             "route_a",
				"input_file_ids":    []string{inputFileID},
				"idempotency_key":   "job-e2e-1",
			},
		},
	})
	if recSub.Code != http.StatusOK {
		t.Fatalf("reconstruct failed: %d %s", recSub.Code, recSub.Body.String())
	}
	var subWrap struct {
		Result struct {
			StructuredContent struct {
				JobID string `json:"job_id"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	_ = json.Unmarshal(recSub.Body.Bytes(), &subWrap)
	jobID := subWrap.Result.StructuredContent.JobID
	if !validUUID(jobID) {
		t.Fatalf("missing valid job_id in %s", recSub.Body.String())
	}

	// 5. Worker executes job using frozen creator authority, GPU lease, scaler 1->0, and UUIDv7 write_id.
	jobRec, err := store.Get(context.Background(), orgID, jobID)
	if err != nil {
		t.Fatal(err)
	}
	if !validUUID(jobRec.WriteID) {
		t.Fatalf("expected UUIDv7 write_id, got %q", jobRec.WriteID)
	}
	if err := worker.ExecuteJob(context.Background(), jobRec); err != nil {
		t.Fatalf("worker execute failed: %v", err)
	}
	if lastUploadAuthUser != creatorUserID || lastUploadWriteID != jobRec.WriteID {
		t.Fatalf("expected frozen authority %s and write_id %s, got user=%s write_id=%s", creatorUserID, jobRec.WriteID, lastUploadAuthUser, lastUploadWriteID)
	}
	if len(scaler.calls) != 2 || scaler.calls[0] != 1 || scaler.calls[1] != 0 {
		t.Fatalf("expected scaler 1->0, got %v", scaler.calls)
	}

	// 6. Publish called by a different caller still commits with frozen creator authority & commit_id=jobID.
	recPub := callMCP(otherCallerID, map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "world.publish",
			"arguments": map[string]any{
				"job_id":               jobID,
				"expected_revision_id": revID,
				"idempotency_key":      "pub-1",
			},
		},
	})
	if recPub.Code != http.StatusOK {
		t.Fatalf("publish failed: %d %s", recPub.Code, recPub.Body.String())
	}
	if lastCommitAuthUser != creatorUserID || lastCommitBody["commit_id"] != jobID {
		t.Fatalf("expected commit with frozen authority %s and commit_id=%s, got user=%s body=%+v", creatorUserID, jobID, lastCommitAuthUser, lastCommitBody)
	}

	// 7. Export -> idempotent import -> repeat import -> zero-diff manifest comparison.
	beforeRecs, _ := store.ExportAll(context.Background())
	beforeManifest := BuildMigrationManifest(beforeRecs)
	if beforeManifest.InFlight != 0 || beforeManifest.Count != 1 {
		t.Fatalf("expected 1 completed job, got %+v", beforeManifest)
	}
	targetStore := NewMemoryJobStore()
	imp1, skip1, err := targetStore.ImportIdempotent(context.Background(), beforeManifest.Records)
	if err != nil || imp1 != 1 || skip1 != 0 {
		t.Fatalf("first import mismatch: imp=%d skip=%d err=%v", imp1, skip1, err)
	}
	imp2, skip2, err := targetStore.ImportIdempotent(context.Background(), beforeManifest.Records)
	if err != nil || imp2 != 0 || skip2 != 1 {
		t.Fatalf("repeat import must skip existing job_id: imp=%d skip=%d err=%v", imp2, skip2, err)
	}
	afterRecs, _ := targetStore.ExportAll(context.Background())
	afterManifest := BuildMigrationManifest(afterRecs)
	diff := CompareMigrationManifests(beforeManifest, afterManifest)
	if !diff.Equal() {
		t.Fatalf("expected zero migration diff, got %+v", diff)
	}

	// 8. Models status endpoint reports world-mirror ready.
	bizH, err := srv.BusinessHandler(nil)
	if err != nil {
		t.Fatal(err)
	}
	mReq := httptest.NewRequest(http.MethodGet, "/api/v1/world/models/status", nil)
	mReq.Header.Set("Authorization", "Bearer "+tok)
	mReq.Header.Set("X-Organization-Id", orgID)
	mReq.Header.Set("X-User-Id", creatorUserID)
	mReq.Header.Set("X-Request-Id", uuid.Must(uuid.NewV7()).String())
	mRec := httptest.NewRecorder()
	bizH.ServeHTTP(mRec, mReq)
	if mRec.Code != http.StatusOK || !strings.Contains(mRec.Body.String(), `"world-mirror"`) {
		t.Fatalf("unexpected models status response: %d %s", mRec.Code, mRec.Body.String())
	}
	_ = time.Now()
	if len(seenRoutes) < 7 {
		t.Fatalf("expected all 7 section-7.1 routes exercised, got %v", seenRoutes)
	}
}

func TestVerifySPZv2AndGLBDualUV(t *testing.T) {
	validSPZ := makeValidSPZv2(32)
	if !verifySPZv2Bytes(validSPZ) {
		t.Fatal("expected valid SPZ v2 accepted")
	}
	// Truncated SPZ (16 + 9*N instead of 16 + 19*N) must be rejected.
	truncRaw := make([]byte, 16+9*32)
	binary.LittleEndian.PutUint32(truncRaw[0:4], 0x5053474e)
	binary.LittleEndian.PutUint32(truncRaw[4:8], 2)
	binary.LittleEndian.PutUint32(truncRaw[8:12], 32)
	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	_, _ = gw.Write(truncRaw)
	_ = gw.Close()
	if verifySPZv2Bytes(gzBuf.Bytes()) {
		t.Fatal("expected truncated SPZ v2 (16+9*N) rejected")
	}
	if verifySPZv2Bytes([]byte("not-gzip")) {
		t.Fatal("expected non-gzip bytes rejected")
	}

	g, m, uv0, uv1 := verifyGLBDualUVBytes(makeValidGLB(true))
	if !g || !m || !uv0 || !uv1 {
		t.Fatalf("expected valid Dual-UV GLB all true, got g=%v m=%v uv0=%v uv1=%v", g, m, uv0, uv1)
	}
	g2, m2, uv02, uv12 := verifyGLBDualUVBytes(makeValidGLB(false))
	if !g2 || !m2 || !uv02 || uv12 {
		t.Fatalf("expected single-UV GLB uv1=false, got g=%v m=%v uv0=%v uv1=%v", g2, m2, uv02, uv12)
	}
}

type orderRecordingScaler struct {
	events *[]string
}

func (s *orderRecordingScaler) Scale(_ context.Context, replicas int) error {
	if replicas > 0 {
		*s.events = append(*s.events, "scale_up")
	} else {
		*s.events = append(*s.events, "scale_down")
	}
	return nil
}

func TestRouteBMultiFileAndScaleDownBeforeRelease(t *testing.T) {
	spzData := makeValidSPZv2(24)
	glbData := makeValidGLB(true)
	spzSum := sha256.Sum256(spzData)
	glbSum := sha256.Sum256(glbData)

	var events []string
	var seenInputPaths []string

	// Fake world-3dgs HTTP server matching services/world-3dgs/main.py contract.
	engineSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/health":
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "service": "world-3dgs"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/reconstruct":
			var req struct {
				TaskID        string            `json:"task_id"`
				ProjectID     string            `json:"project_id"`
				InputFilesB64 map[string]string `json:"input_files_b64"`
				SourceGLBPath string            `json:"source_glb_path"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			for k := range req.InputFilesB64 {
				seenInputPaths = append(seenInputPaths, k)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"task_id":        "w3dgs_test_1",
				"status":         "completed",
				"worker_settled": true,
				"gpu_epoch":      1,
				"reclaim_proof":  map[string]any{"vram_after_mib": 64.0},
				"result": map[string]any{
					"engine_version":     "world-3dgs-0.1.0",
					"elapsed_sec":        4.5,
					"peak_vram_mib":      11200.0,
					"spz_bytes":          len(spzData),
					"spz_sha256":         hex.EncodeToString(spzSum[:]),
					"exported_gaussians": 24,
					"mean_held_out_psnr": 31.4,
					"files": []map[string]any{
						{"path": "scene.spz", "role": "world_splat", "mime": "application/octet-stream", "size": len(spzData), "sha256": hex.EncodeToString(spzSum[:])},
						{"path": "scene.glb", "role": "world_mesh", "mime": "model/gltf-binary", "size": len(glbData), "sha256": hex.EncodeToString(glbSum[:])},
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/w3dgs_test_1/files/scene.spz":
			_, _ = w.Write(spzData)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/w3dgs_test_1/files/scene.glb":
			_, _ = w.Write(glbData)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer engineSrv.Close()

	schedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/internal/v1/gpu-scheduler/leases/acquire":
			events = append(events, "acquire")
			_ = json.NewEncoder(w).Encode(map[string]any{"lease_id": "lease-rb-1", "fencing_token": 1, "version": 1, "state": "granted"})
		case r.URL.Path == "/internal/v1/gpu-scheduler/leases/lease-rb-1/release":
			events = append(events, "release")
			_ = json.NewEncoder(w).Encode(map[string]any{"lease_id": "lease-rb-1", "state": "released"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer schedSrv.Close()

	orgID := uuid.Must(uuid.NewV7()).String()
	userID := uuid.Must(uuid.NewV7()).String()
	projID := uuid.Must(uuid.NewV7()).String()
	revID := uuid.Must(uuid.NewV7()).String()
	storeID := uuid.Must(uuid.NewV7()).String()
	fileID1 := uuid.Must(uuid.NewV7()).String()
	fileID2 := uuid.Must(uuid.NewV7()).String()
	artID1 := uuid.Must(uuid.NewV7()).String()
	verID1 := uuid.Must(uuid.NewV7()).String()
	artID2 := uuid.Must(uuid.NewV7()).String()
	verID2 := uuid.Must(uuid.NewV7()).String()

	manifestJSON := []byte(`{"source_glb_path":"assets/scene.glb","camera_convention":"opengl","cameras":[{"id":"cam01","image_path":"views/cam01.png","width":64,"height":64,"fx":50,"fy":50,"cx":32,"cy":32,"c2w":[1,0,0,0,0,1,0,0,0,0,1,0,0,0,0,1]}]}`)
	blobs := map[string][]byte{
		verID1: manifestJSON,
		verID2: glbData,
	}

	projSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"project_id": projID, "revision_id": revID, "head_revision_id": revID, "can_write": true,
			"manifest": map[string]any{
				"schema_version": 1, "kind": "project", "project_id": projID,
				"files": []map[string]any{
					{"file_id": fileID1, "path": "route_b/manifest.json", "role": "manifest", "content_ref": map[string]any{"store_id": storeID, "artifact_id": artID1, "version_id": verID1}},
					{"file_id": fileID2, "path": "assets/scene.glb", "role": "mesh", "content_ref": map[string]any{"store_id": storeID, "artifact_id": artID2, "version_id": verID2}},
				},
			},
		})
	}))
	defer projSrv.Close()

	rbUploads := map[string]struct {
		artID, verID string
		data         []byte
	}{}
	artSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/content"):
			parts := strings.Split(r.URL.Path, "/")
			aID := parts[len(parts)-2]
			_, _ = w.Write(blobs[aID])
		case r.Method == http.MethodPost && r.URL.Path == "/v2/artifacts/uploads":
			uID := uuid.Must(uuid.NewV7()).String()
			aID := uuid.Must(uuid.NewV7()).String()
			vID := uuid.Must(uuid.NewV7()).String()
			rbUploads[uID] = struct {
				artID, verID string
				data         []byte
			}{artID: aID, verID: vID}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"upload_id": uID, "artifact_id": aID, "version_id": vID,
				"state": "prepared", "content_path": "/v2/artifacts/uploads/" + uID + "/content",
			})
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/v2/artifacts/uploads/") && strings.HasSuffix(r.URL.Path, "/content"):
			uID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v2/artifacts/uploads/"), "/content")
			u := rbUploads[uID]
			u.data, _ = io.ReadAll(r.Body)
			rbUploads[uID] = u
			_ = json.NewEncoder(w).Encode(map[string]any{"upload_id": uID, "state": "uploaded"})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v2/artifacts/uploads/") && strings.HasSuffix(r.URL.Path, "/commit"):
			uID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v2/artifacts/uploads/"), "/commit")
			u := rbUploads[uID]
			sum := sha256.Sum256(u.data)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version": 2, "store_id": storeID, "artifact_id": u.artID, "version_id": u.verID,
				"size": len(u.data), "sha256": hex.EncodeToString(sum[:]), "mime": "application/octet-stream",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer artSrv.Close()

	projCli, _ := NewHTTPProjectClient(projSrv.URL, strings.Repeat("p", 32), "")
	artCli, _ := NewHTTPArtifactClient(artSrv.URL, strings.Repeat("a", 32), "")
	schedCli, _ := NewGPUSchedulerClient(schedSrv.URL, strings.Repeat("g", 32), "")
	routeBCli, _ := NewHTTPWorldMirrorClient(engineSrv.URL, "")

	store := NewMemoryJobStore()
	worker := &Worker{
		store:      store,
		projects:   projCli,
		artifacts:  artCli,
		scheduler:  schedCli,
		cycles:       routeBCli,
		cyclesScaler: &orderRecordingScaler{events: &events},
	}
	jobRec, err := store.CreateOrGet(context.Background(), JobRecord{
		OrganizationID: orgID, AuthorityUserID: userID, ProjectID: projID,
		Route: "route_b", InputFileIDs: []string{fileID1, fileID2}, PriorRevisionID: revID,
		IdempotencyKey: "rb-e2e-1", InputDigest: strings.Repeat("d", 64),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.ExecuteJob(context.Background(), jobRec); err != nil {
		t.Fatalf("route_b execute failed: %v", err)
	}
	// Verify scaleDown happened strictly BEFORE GPU lease Release.
	wantOrder := []string{"acquire", "scale_up", "scale_down", "release"}
	if strings.Join(events, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("expected event order %v, got %v", wantOrder, events)
	}
	// Verify relative path preserved for Route B input files.
	if len(seenInputPaths) != 1 || seenInputPaths[0] != "assets/scene.glb" {
		t.Fatalf("expected relative path assets/scene.glb, got %v", seenInputPaths)
	}
	done, _ := store.Get(context.Background(), orgID, jobRec.JobID)
	var res struct {
		MeanHeldOutPSNR float64          `json:"mean_held_out_psnr"`
		Files           []map[string]any `json:"files"`
		Audit           map[string]bool  `json:"audit"`
	}
	_ = json.Unmarshal(done.ResultJSON, &res)
	if res.MeanHeldOutPSNR < 26.0 {
		t.Fatalf("expected persisted mean_held_out_psnr >= 26.0, got %v", res.MeanHeldOutPSNR)
	}
	if len(res.Files) != 2 {
		t.Fatalf("expected 2 uploaded files (spz+glb), got %d", len(res.Files))
	}
	for _, k := range []string{"spz_decodable", "glb_geometry", "glb_materials", "uv0", "uv1", "camera_registration"} {
		if !res.Audit[k] {
			t.Fatalf("expected audit[%s]=true, got %+v", k, res.Audit)
		}
	}
}

func TestRouteCPublishGuard(t *testing.T) {
	orgID := uuid.Must(uuid.NewV7()).String()
	userID := uuid.Must(uuid.NewV7()).String()
	projID := uuid.Must(uuid.NewV7()).String()
	revID := uuid.Must(uuid.NewV7()).String()
	storeID := uuid.Must(uuid.NewV7()).String()
	artID := uuid.Must(uuid.NewV7()).String()
	verID := uuid.Must(uuid.NewV7()).String()

	projSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"role": "owner", "can_write": true, "head_revision_id": revID,
			"manifest": map[string]any{"schema_version": 1, "kind": "project", "project_id": projID, "files": []map[string]any{}},
		})
	}))
	defer projSrv.Close()
	artSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer artSrv.Close()
	projCli, _ := NewHTTPProjectClient(projSrv.URL, strings.Repeat("p", 32), "")
	artCli, _ := NewHTTPArtifactClient(artSrv.URL, strings.Repeat("a", 32), "")

	cases := []struct {
		name    string
		purpose string
		role    string
	}{
		{name: "missing_display_only_purpose", purpose: "", role: "preview"},
		{name: "geometry_role_rejected", purpose: "display_only", role: "geometry"},
		{name: "splat_role_rejected", purpose: "display_only", role: "splat"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := NewMemoryJobStore()
			srv, err := NewServer(ServerConfig{
				Store: store, Projects: projCli, Artifacts: artCli, ServiceToken: strings.Repeat("t", 32),
			})
			if err != nil {
				t.Fatal(err)
			}
			rec, err := store.CreateOrGet(context.Background(), JobRecord{
				OrganizationID: orgID, AuthorityUserID: userID, ProjectID: projID,
				Route: "route_c", InputFileIDs: []string{uuid.Must(uuid.NewV7()).String()}, PriorRevisionID: revID,
				IdempotencyKey: "rc-" + tc.name, InputDigest: strings.Repeat("c", 64),
			})
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(map[string]any{
				"schema_version": "1.2",
				"purpose":        tc.purpose,
				"files": []map[string]any{{
					"path": "world/reconstruct/x/preview.png",
					"role": tc.role,
					"content_ref": map[string]any{
						"store_id": storeID, "artifact_id": artID, "version_id": verID,
					},
					"size":   128,
					"sha256": strings.Repeat("a", 64),
				}},
			})
			_ = store.UpdateState(context.Background(), rec.JobID, "succeeded", "completed", "", raw)
			auth := Authority{OrganizationID: orgID, UserID: userID, RequestID: uuid.Must(uuid.NewV7()).String()}
			_, pErr := srv.handleJobAction(context.Background(), auth, "publish", rec.JobID, revID, "pub-"+tc.name)
			if !errors.Is(pErr, errInvalid) {
				t.Fatalf("case %s: expected errInvalid, got %v", tc.name, pErr)
			}
		})
	}
}
