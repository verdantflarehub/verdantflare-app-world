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
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

type fakeProjectClient struct {
	openResp      ProjectOpenResponse
	openErr       error
	commitResp    ProjectCommitResponse
	commitErr     error
	lastOpenAuth  Authority
	lastCommit    map[string]any
	lastCommitAuth Authority
}

func (f *fakeProjectClient) Open(_ context.Context, auth Authority, projectID, _ string, _ bool) (ProjectOpenResponse, error) {
	f.lastOpenAuth = auth
	if f.openErr != nil {
		return ProjectOpenResponse{}, f.openErr
	}
	out := f.openResp
	if out.ProjectID == "" {
		out.ProjectID = projectID
	}
	return out, nil
}

func (f *fakeProjectClient) Commit(_ context.Context, auth Authority, payload map[string]any) (ProjectCommitResponse, error) {
	f.lastCommitAuth = auth
	f.lastCommit = payload
	if f.commitErr != nil {
		return ProjectCommitResponse{}, f.commitErr
	}
	return f.commitResp, nil
}

type fakeArtifactClient struct {
	blobs        map[string][]byte
	uploads      map[string]ArtifactUploadReceipt
	lastAuth     Authority
	lastWriteID  string
}

func (f *fakeArtifactClient) GetMetadata(_ context.Context, auth Authority, versionID, _ string) (ArtifactMetadata, error) {
	f.lastAuth = auth
	b, ok := f.blobs[versionID]
	if !ok {
		return ArtifactMetadata{}, errNotFound
	}
	s := sha256.Sum256(b)
	return ArtifactMetadata{VersionID: versionID, Size: int64(len(b)), SHA256: hex.EncodeToString(s[:])}, nil
}

func (f *fakeArtifactClient) DownloadContent(_ context.Context, auth Authority, versionID, _ string, w io.Writer, maxBytes int64) (int64, error) {
	f.lastAuth = auth
	b, ok := f.blobs[versionID]
	if !ok {
		return 0, errNotFound
	}
	if int64(len(b)) > maxBytes {
		return 0, errInvalid
	}
	n, err := w.Write(b)
	return int64(n), err
}

func (f *fakeArtifactClient) UploadImmutable(_ context.Context, auth Authority, writeID, _ string, _ string, data []byte) (ArtifactUploadReceipt, error) {
	f.lastAuth = auth
	f.lastWriteID = writeID
	if prev, ok := f.uploads[writeID]; ok {
		return prev, nil
	}
	ver := uuid.Must(uuid.NewV7()).String()
	f.blobs[ver] = append([]byte(nil), data...)
	s := sha256.Sum256(data)
	rcpt := ArtifactUploadReceipt{
		UploadID:    "upl-" + writeID,
		ContentPath: "/v2/artifacts/uploads/upl-" + writeID + "/content",
		VersionID:   ver,
		SizeBytes:   int64(len(data)),
		SHA256:      hex.EncodeToString(s[:]),
	}
	f.uploads[writeID] = rcpt
	return rcpt, nil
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

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v2/artifacts/uploads":
			seenSteps = append(seenSteps, "create")
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			seenWriteID, _ = req["write_id"].(string)
			cp := "/v2/artifacts/uploads/upl-123/content"
			if badContentPath {
				cp = "/v2/artifacts/uploads/other/evil"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"upload_id":    "upl-123",
				"content_path": cp,
			})
		case r.Method == http.MethodPut && r.URL.Path == "/v2/artifacts/uploads/upl-123/content":
			seenSteps = append(seenSteps, "put")
			bodyBuf, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/v2/artifacts/uploads/upl-123/commit":
			seenSteps = append(seenSteps, "commit")
			sum := sha256.Sum256(bodyBuf)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version_id": uuid.Must(uuid.NewV7()).String(),
				"sha256":     hex.EncodeToString(sum[:]),
				"size_bytes": len(bodyBuf),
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
	rcpt, err := cli.UploadImmutable(context.Background(), auth, "wm-write-1", uuid.Must(uuid.NewV7()).String(), "model/spz", []byte("spz-bytes"))
	if err != nil {
		t.Fatalf("upload failed: %v", err)
	}
	if strings.Join(seenSteps, ",") != "create,put,commit" || seenWriteID != "wm-write-1" || rcpt.VersionID == "" {
		t.Fatalf("unexpected upload sequence: steps=%v writeID=%q rcpt=%+v", seenSteps, seenWriteID, rcpt)
	}

	badContentPath = true
	if _, err := cli.UploadImmutable(context.Background(), auth, "wm-write-2", uuid.Must(uuid.NewV7()).String(), "model/spz", []byte("spz-bytes")); err == nil {
		t.Fatal("expected mismatched content_path to be rejected")
	}
}

func TestWorldMCPToolsLifecycleFrozenAuthorityAndMigration(t *testing.T) {
	orgID := uuid.Must(uuid.NewV7()).String()
	creatorUserID := uuid.Must(uuid.NewV7()).String()
	otherCallerID := uuid.Must(uuid.NewV7()).String()
	projID := uuid.Must(uuid.NewV7()).String()
	revID := uuid.Must(uuid.NewV7()).String()
	newRevID := uuid.Must(uuid.NewV7()).String()
	inputFileID := uuid.Must(uuid.NewV7()).String()
	inputVerID := uuid.Must(uuid.NewV7()).String()

	openResp := ProjectOpenResponse{
		ProjectID:      projID,
		HeadRevisionID: revID,
		Writable:       true,
	}
	openResp.Manifest.Files = append(openResp.Manifest.Files, struct {
		ID      string `json:"id"`
		Path    string `json:"path"`
		Content struct {
			VersionID string `json:"version_id"`
		} `json:"content"`
	}{
		ID:   inputFileID,
		Path: "ref/front.png",
		Content: struct {
			VersionID string `json:"version_id"`
		}{VersionID: inputVerID},
	})
	projCli := &fakeProjectClient{
		openResp:   openResp,
		commitResp: ProjectCommitResponse{ProjectID: projID, RevisionID: newRevID},
	}
	artCli := &fakeArtifactClient{
		blobs:   map[string][]byte{inputVerID: []byte("png-data")},
		uploads: map[string]ArtifactUploadReceipt{},
	}
	store := NewMemoryJobStore()
	worker := &Worker{
		store:     store,
		projects:  projCli,
		artifacts: artCli,
		mirror:    &fakeWorldMirror{spz: []byte("fake-spz-payload")},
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

	// 1. tools/list returns exactly the 5 job tools.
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
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil || len(listResp.Result.Tools) != 5 {
		t.Fatalf("expected 5 tools, got %d (%s)", len(listResp.Result.Tools), rec.Body.String())
	}

	// 2. Frozen submissions reject world.reconstruct with 503.
	srv.SetFrozen(true)
	recFrozen := callMCP(creatorUserID, map[string]any{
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
				"idempotency_key":   "job-frozen-1",
			},
		},
	})
	if recFrozen.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when frozen, got %d %s", recFrozen.Code, recFrozen.Body.String())
	}
	srv.SetFrozen(false)

	// 3. Submit job via MCP world.reconstruct.
	recSub := callMCP(creatorUserID, map[string]any{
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
	if jobID == "" {
		t.Fatalf("missing job_id in %s", recSub.Body.String())
	}

	// 4. Worker executes job using frozen creator authority & stable write_id.
	jobRec, err := store.Get(context.Background(), orgID, jobID)
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.ExecuteJob(context.Background(), jobRec); err != nil {
		t.Fatalf("worker execute failed: %v", err)
	}
	if artCli.lastAuth.UserID != creatorUserID || artCli.lastWriteID != jobRec.WriteID+"-spz" {
		t.Fatalf("expected frozen authority %s and write_id %s-spz, got user=%s write_id=%s", creatorUserID, jobRec.WriteID, artCli.lastAuth.UserID, artCli.lastWriteID)
	}

	// 5. Publish called by a different caller still commits with frozen creator authority & commit_id=jobID.
	recPub := callMCP(otherCallerID, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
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
	if projCli.lastCommitAuth.UserID != creatorUserID || projCli.lastCommit["commit_id"] != jobID {
		t.Fatalf("expected commit with frozen authority %s and commit_id=%s, got auth=%+v payload=%+v", creatorUserID, jobID, projCli.lastCommitAuth, projCli.lastCommit)
	}

	// 6. Export -> idempotent import -> repeat import -> zero-diff manifest comparison.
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

	// 7. Models status endpoint reports world-mirror ready.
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
}
