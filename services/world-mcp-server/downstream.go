package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

var (
	errForbidden  = errors.New("FORBIDDEN")
	errNotFound   = errors.New("NOT_FOUND")
	errConflict   = errors.New("CONFLICT")
	errInvalid    = errors.New("INVALID_ARGUMENT")
	errDependency = errors.New("DEPENDENCY_UNAVAILABLE")
)

var artifactContentPathPattern = regexp.MustCompile(`^/v2/artifacts/uploads/[A-Za-z0-9._-]+/content$`)

type Authority struct {
	UserID         string `json:"user_id"`
	OrganizationID string `json:"organization_id"`
	RequestID      string `json:"request_id"`
}

func newHTTPClientWithCA(caFile string, timeout time.Duration) (*http.Client, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	if strings.TrimSpace(caFile) != "" {
		pemBytes, err := os.ReadFile(caFile)
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, errors.New("invalid CA certificate")
		}
		tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

func validateIndependentTokens(tokens ...string) error {
	seen := make(map[string]bool, len(tokens))
	for _, tok := range tokens {
		if len(tok) < 32 || strings.ContainsAny(tok, " \r\n\t") || seen[tok] {
			return errors.New("independent >=32-byte service tokens are required")
		}
		seen[tok] = true
	}
	return nil
}

// ContentRef matches app-project and station-artifact v2 ContentRef wire format.
type ContentRef struct {
	StoreID    string `json:"store_id"`
	ArtifactID string `json:"artifact_id"`
	VersionID  string `json:"version_id"`
}

func (r ContentRef) Valid() bool {
	return validUUID(r.StoreID) && validUUID(r.ArtifactID) && validUUID(r.VersionID)
}

// ProjectFile matches app-project internal/project.File wire format.
type ProjectFile struct {
	FileID     string     `json:"file_id"`
	Path       string     `json:"path"`
	Role       string     `json:"role"`
	ContentRef ContentRef `json:"content_ref"`
}

// ProjectOpenResponse matches app-project internal/project.OpenResult wire format.
type ProjectOpenResponse struct {
	ProjectID      string `json:"project_id"`
	RevisionID     string `json:"revision_id"`
	HeadRevisionID string `json:"head_revision_id"`
	CanWrite       bool   `json:"can_write"`
	Manifest       struct {
		Files []ProjectFile `json:"files"`
	} `json:"manifest"`
}

// ProjectCommitResponse matches app-project internal/project.Result wire format.
type ProjectCommitResponse struct {
	ProjectID  string `json:"project_id"`
	RevisionID string `json:"revision_id"`
}

type ProjectClient interface {
	Open(ctx context.Context, auth Authority, projectID, revisionID string, requireWrite bool) (ProjectOpenResponse, error)
	Commit(ctx context.Context, auth Authority, payload map[string]any) (ProjectCommitResponse, error)
}

type HTTPProjectClient struct {
	baseURL string
	token   string
	client  *http.Client
}

func NewHTTPProjectClient(baseURL, token, caFile string) (*HTTPProjectClient, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("invalid PROJECT_SERVICE_URL")
	}
	if len(token) < 32 || strings.ContainsAny(token, " \r\n\t") {
		return nil, errors.New("invalid WORLD_MCP_PROJECT_SERVICE_TOKEN")
	}
	client, err := newHTTPClientWithCA(caFile, 30*time.Second)
	if err != nil {
		return nil, err
	}
	return &HTTPProjectClient{baseURL: u.String(), token: token, client: client}, nil
}

func (c *HTTPProjectClient) postJSON(ctx context.Context, auth Authority, endpoint string, body any, dst any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return errInvalid
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+endpoint, bytes.NewReader(raw))
	if err != nil {
		return errDependency
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("X-User-Id", auth.UserID)
	req.Header.Set("X-Organization-Id", auth.OrganizationID)
	req.Header.Set("X-Request-Id", auth.RequestID)
	resp, err := c.client.Do(req)
	if err != nil {
		return errDependency
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return errDependency
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return json.Unmarshal(data, dst)
	case http.StatusForbidden:
		return errForbidden
	case http.StatusNotFound:
		return errNotFound
	case http.StatusConflict:
		return errConflict
	case http.StatusBadRequest:
		return errInvalid
	default:
		return errDependency
	}
}

func (c *HTTPProjectClient) Open(ctx context.Context, auth Authority, projectID, revisionID string, requireWrite bool) (ProjectOpenResponse, error) {
	var out ProjectOpenResponse
	payload := map[string]any{
		"project_id": projectID,
	}
	if requireWrite {
		payload["require_write"] = true
	}
	if revisionID != "" {
		payload["revision_id"] = revisionID
	}
	err := c.postJSON(ctx, auth, "/internal/v1/project/open", payload, &out)
	return out, err
}

func (c *HTTPProjectClient) Commit(ctx context.Context, auth Authority, payload map[string]any) (ProjectCommitResponse, error) {
	var out ProjectCommitResponse
	err := c.postJSON(ctx, auth, "/internal/v1/project/commit", payload, &out)
	return out, err
}

// ArtifactMetadata matches station-artifact v2 Version JSON wire format.
type ArtifactMetadata struct {
	StoreID    string `json:"store_id"`
	ArtifactID string `json:"artifact_id"`
	VersionID  string `json:"version_id"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256"`
}

type ArtifactUploadReceipt struct {
	UploadID    string `json:"upload_id"`
	ContentPath string `json:"content_path"`
	StoreID     string `json:"store_id"`
	ArtifactID  string `json:"artifact_id"`
	VersionID   string `json:"version_id"`
	SizeBytes   int64  `json:"size"`
	SHA256      string `json:"sha256"`
}

type ArtifactClient interface {
	GetMetadata(ctx context.Context, auth Authority, ref ContentRef, projectID, revisionID string) (ArtifactMetadata, error)
	DownloadContent(ctx context.Context, auth Authority, ref ContentRef, projectID, revisionID string, w io.Writer, maxBytes int64) (int64, error)
	UploadImmutable(ctx context.Context, auth Authority, writeID, projectID, mediaType string, data []byte) (ArtifactUploadReceipt, error)
}

type HTTPArtifactClient struct {
	baseURL string
	token   string
	client  *http.Client
}

func NewHTTPArtifactClient(baseURL, token, caFile string) (*HTTPArtifactClient, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("invalid ARTIFACT_URL")
	}
	if len(token) < 32 || strings.ContainsAny(token, " \r\n\t") {
		return nil, errors.New("invalid WORLD_MCP_ARTIFACT_SERVICE_TOKEN")
	}
	client, err := newHTTPClientWithCA(caFile, 2*time.Minute)
	if err != nil {
		return nil, err
	}
	return &HTTPArtifactClient{baseURL: u.String(), token: token, client: client}, nil
}

func (c *HTTPArtifactClient) applyHeaders(req *http.Request, auth Authority) {
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("X-User-Id", auth.UserID)
	req.Header.Set("X-Organization-Id", auth.OrganizationID)
	req.Header.Set("X-Request-Id", auth.RequestID)
}

func mapArtifactStatus(status int) error {
	switch status {
	case http.StatusForbidden:
		return errForbidden
	case http.StatusNotFound:
		return errNotFound
	case http.StatusConflict:
		return errConflict
	case http.StatusBadRequest:
		return errInvalid
	default:
		return errDependency
	}
}

func buildArtifactQueryPath(ref ContentRef, projectID, revisionID string, content bool) string {
	q := url.Values{
		"store_id":    {ref.StoreID},
		"artifact_id": {ref.ArtifactID},
	}
	if projectID != "" {
		q.Set("project_id", projectID)
	}
	if revisionID != "" {
		q.Set("project_revision_id", revisionID)
	}
	suffix := ""
	if content {
		suffix = "/content"
	}
	return "/v2/artifacts/" + url.PathEscape(ref.VersionID) + suffix + "?" + q.Encode()
}

func (c *HTTPArtifactClient) GetMetadata(ctx context.Context, auth Authority, ref ContentRef, projectID, revisionID string) (ArtifactMetadata, error) {
	if !ref.Valid() {
		return ArtifactMetadata{}, errInvalid
	}
	endpoint := c.baseURL + buildArtifactQueryPath(ref, projectID, revisionID, false)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return ArtifactMetadata{}, errDependency
	}
	c.applyHeaders(req, auth)
	resp, err := c.client.Do(req)
	if err != nil {
		return ArtifactMetadata{}, errDependency
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ArtifactMetadata{}, mapArtifactStatus(resp.StatusCode)
	}
	var out ArtifactMetadata
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return ArtifactMetadata{}, errDependency
	}
	return out, nil
}

func (c *HTTPArtifactClient) DownloadContent(ctx context.Context, auth Authority, ref ContentRef, projectID, revisionID string, w io.Writer, maxBytes int64) (int64, error) {
	if !ref.Valid() {
		return 0, errInvalid
	}
	endpoint := c.baseURL + buildArtifactQueryPath(ref, projectID, revisionID, true)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, errDependency
	}
	c.applyHeaders(req, auth)
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, errDependency
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, mapArtifactStatus(resp.StatusCode)
	}
	n, err := io.Copy(w, io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return n, errDependency
	}
	if n > maxBytes {
		return n, errInvalid
	}
	return n, nil
}

// UploadImmutable executes the exact 3-step Artifact v2 upload protocol specified
// in design section 7.1 item 5 and station-artifact internal/httpapi/server.go:
//  1. POST /v2/artifacts/uploads (idempotent by UUIDv7 write_id)
//  2. Verify returned content_path matches /v2/artifacts/uploads/{uploadId}/content
//     and PUT raw body to content_path (when state == "prepared")
//  3. POST /v2/artifacts/uploads/{uploadId}/commit with empty body
func (c *HTTPArtifactClient) UploadImmutable(ctx context.Context, auth Authority, writeID, projectID, mediaType string, data []byte) (ArtifactUploadReceipt, error) {
	if !validUUID(writeID) || !validUUID(projectID) || len(data) == 0 {
		return ArtifactUploadReceipt{}, errInvalid
	}
	if strings.TrimSpace(mediaType) == "" {
		mediaType = "application/octet-stream"
	}
	sum := sha256.Sum256(data)
	expectedSHA := hex.EncodeToString(sum[:])

	// Step 1: Create upload (matches artifact.PrepareRequest)
	createPayload, _ := json.Marshal(map[string]any{
		"write_id": writeID,
		"source": map[string]any{
			"kind":       "user_edit",
			"project_id": projectID,
		},
		"sha256": expectedSHA,
		"size":   len(data),
		"mime":   mediaType,
	})
	req1, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v2/artifacts/uploads", bytes.NewReader(createPayload))
	if err != nil {
		return ArtifactUploadReceipt{}, errDependency
	}
	req1.Header.Set("Content-Type", "application/json")
	c.applyHeaders(req1, auth)
	resp1, err := c.client.Do(req1)
	if err != nil {
		return ArtifactUploadReceipt{}, errDependency
	}
	defer resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK && resp1.StatusCode != http.StatusCreated {
		return ArtifactUploadReceipt{}, mapArtifactStatus(resp1.StatusCode)
	}
	var created struct {
		UploadID    string `json:"upload_id"`
		VersionID   string `json:"version_id"`
		ArtifactID  string `json:"artifact_id"`
		State       string `json:"state"`
		ContentPath string `json:"content_path"`
	}
	if err := json.NewDecoder(io.LimitReader(resp1.Body, 1<<20)).Decode(&created); err != nil {
		return ArtifactUploadReceipt{}, errDependency
	}
	expectedContentPath := "/v2/artifacts/uploads/" + created.UploadID + "/content"
	if created.UploadID == "" || !artifactContentPathPattern.MatchString(created.ContentPath) || created.ContentPath != expectedContentPath {
		return ArtifactUploadReceipt{}, errDependency
	}

	// Step 2: PUT content to exact verified content_path when prepared
	if created.State != "committed" {
		req2, err := http.NewRequestWithContext(ctx, http.MethodPut, c.baseURL+created.ContentPath, bytes.NewReader(data))
		if err != nil {
			return ArtifactUploadReceipt{}, errDependency
		}
		req2.Header.Set("Content-Type", "application/octet-stream")
		req2.ContentLength = int64(len(data))
		c.applyHeaders(req2, auth)
		resp2, err := c.client.Do(req2)
		if err != nil {
			return ArtifactUploadReceipt{}, errDependency
		}
		defer resp2.Body.Close()
		if resp2.StatusCode != http.StatusOK && resp2.StatusCode != http.StatusNoContent {
			return ArtifactUploadReceipt{}, mapArtifactStatus(resp2.StatusCode)
		}
	}

	// Step 3: Commit upload (station-artifact requires an empty body)
	commitPath := "/v2/artifacts/uploads/" + url.PathEscape(created.UploadID) + "/commit"
	req3, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+commitPath, nil)
	if err != nil {
		return ArtifactUploadReceipt{}, errDependency
	}
	c.applyHeaders(req3, auth)
	resp3, err := c.client.Do(req3)
	if err != nil {
		return ArtifactUploadReceipt{}, errDependency
	}
	defer resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK {
		return ArtifactUploadReceipt{}, mapArtifactStatus(resp3.StatusCode)
	}
	var committed struct {
		StoreID    string `json:"store_id"`
		ArtifactID string `json:"artifact_id"`
		VersionID  string `json:"version_id"`
		SHA256     string `json:"sha256"`
		Size       int64  `json:"size"`
	}
	if err := json.NewDecoder(io.LimitReader(resp3.Body, 1<<20)).Decode(&committed); err != nil {
		return ArtifactUploadReceipt{}, errDependency
	}
	if !validUUID(committed.StoreID) || !validUUID(committed.ArtifactID) || !validUUID(committed.VersionID) || (committed.SHA256 != "" && committed.SHA256 != expectedSHA) {
		return ArtifactUploadReceipt{}, errDependency
	}
	return ArtifactUploadReceipt{
		UploadID:    created.UploadID,
		ContentPath: created.ContentPath,
		StoreID:     committed.StoreID,
		ArtifactID:  committed.ArtifactID,
		VersionID:   committed.VersionID,
		SizeBytes:   int64(len(data)),
		SHA256:      expectedSHA,
	}, nil
}
