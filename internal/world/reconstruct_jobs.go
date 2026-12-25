package world

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var errJobNotReady = errors.New("JOB_NOT_READY")
var errPackageSize = errors.New("PACKAGE_SIZE_EXCEEDED")

type reconstructRequest struct {
	Project string   `json:"project_id"`
	Prior   string   `json:"prior_revision_id"`
	Route   string   `json:"route"`
	Inputs  []string `json:"input_file_ids"`
	Key     string   `json:"idempotency_key"`
}

type reconstructionStatus struct {
	ID       string    `json:"job_id"`
	State    string    `json:"state"`
	Stage    string    `json:"stage"`
	Attempt  int       `json:"attempt"`
	Updated  time.Time `json:"updated_at"`
	Revision string    `json:"published_revision_id,omitempty"`
}

type reconstructListRequest struct {
	Project string `json:"project_id"`
	Status  string `json:"status"`
	Route   string `json:"route"`
	Query   string `json:"q"`
}

type reconstructListItem struct {
	JobID             string           `json:"job_id"`
	ProjectID         string           `json:"project_id"`
	Route             string           `json:"route"`
	State             string           `json:"state"`
	Stage             string           `json:"stage"`
	Attempt           int              `json:"attempt"`
	IdempotencyKey    string           `json:"idempotency_key"`
	InputDigest       string           `json:"input_digest"`
	InputCount        int              `json:"input_count"`
	PriorRevisionID   string           `json:"prior_revision_id"`
	PublishedRevision string           `json:"published_revision_id,omitempty"`
	UpdatedAt         time.Time        `json:"updated_at"`
	CreatedAt         string           `json:"created_at,omitempty"`
	CompletedAt       string           `json:"completed_at,omitempty"`
	Title             string           `json:"title,omitempty"`
	EngineVersion     string           `json:"engine_version,omitempty"`
	TotalSeconds      *float64         `json:"total_seconds,omitempty"`
	PeakVramMiB       *float64         `json:"peak_vram_mib,omitempty"`
	ExportedGaussians *int64           `json:"exported_gaussians,omitempty"`
	SpzBytes          *int64           `json:"spz_bytes,omitempty"`
	SpzPath           string           `json:"spz_path,omitempty"`
	SpzSHA256         string           `json:"spz_sha256,omitempty"`
	InputPreview      string           `json:"input_preview,omitempty"`
	OutputPreview     string           `json:"output_preview,omitempty"`
	AssetID           string           `json:"asset_id,omitempty"`
	AssetVersionID    string           `json:"asset_version_id,omitempty"`
	Files             []map[string]any `json:"files,omitempty"`
}

func (s *Service) reconstructList(ctx context.Context, p Principal, r reconstructListRequest) (any, error) {
	rows, err := s.db.Query(ctx, `SELECT job_id, project_id, route, state, stage, attempt,
 idempotency_key, input_digest, cardinality(input_file_ids), prior_revision_id,
 coalesce(published_revision_id,''), updated_at, result_json
 FROM studio.world_reconstruct_jobs
 WHERE organization_id=$1
 ORDER BY updated_at DESC
 LIMIT 200`, p.OrganizationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	counts := map[string]int{"queued": 0, "running": 0, "succeeded": 0, "failed": 0, "cancelled": 0, "stale": 0}
	staleCutoff := time.Now().Add(-30 * time.Minute)
	projSet := map[string]bool{}
	projects := []string{}
	items := []reconstructListItem{}
	q := strings.ToLower(strings.TrimSpace(r.Query))
	wantProject := strings.TrimSpace(r.Project)
	if wantProject == "all" {
		wantProject = ""
	}
	wantStatus := strings.TrimSpace(r.Status)
	if wantStatus == "all" {
		wantStatus = ""
	}
	wantRoute := strings.TrimSpace(r.Route)
	if wantRoute == "all" {
		wantRoute = ""
	}

	for rows.Next() {
		var it reconstructListItem
		var resRaw []byte
		if err := rows.Scan(&it.JobID, &it.ProjectID, &it.Route, &it.State, &it.Stage, &it.Attempt,
			&it.IdempotencyKey, &it.InputDigest, &it.InputCount, &it.PriorRevisionID,
			&it.PublishedRevision, &it.UpdatedAt, &resRaw); err != nil {
			return nil, err
		}
		if len(resRaw) > 0 {
			var meta struct {
				Title             string           `json:"title"`
				EngineVersion     string           `json:"engine_version"`
				CreatedAt         string           `json:"created_at"`
				CompletedAt       string           `json:"completed_at"`
				TotalSeconds      *float64         `json:"total_seconds"`
				PeakVramMiB       *float64         `json:"peak_vram_mib"`
				ExportedGaussians *int64           `json:"exported_gaussians"`
				SpzBytes          *int64           `json:"spz_bytes"`
				SpzPath           string           `json:"spz_path"`
				SpzSHA256         string           `json:"spz_sha256"`
				InputPreview      string           `json:"input_preview"`
				OutputPreview     string           `json:"output_preview"`
				AssetID           string           `json:"asset_id"`
				AssetVersionID    string           `json:"asset_version_id"`
				Files             []map[string]any `json:"files"`
			}
			if json.Unmarshal(resRaw, &meta) == nil {
				it.Title = meta.Title
				it.EngineVersion = meta.EngineVersion
				it.CreatedAt = meta.CreatedAt
				it.CompletedAt = meta.CompletedAt
				it.TotalSeconds = meta.TotalSeconds
				it.PeakVramMiB = meta.PeakVramMiB
				it.ExportedGaussians = meta.ExportedGaussians
				it.SpzBytes = meta.SpzBytes
				it.SpzPath = meta.SpzPath
				it.SpzSHA256 = meta.SpzSHA256
				it.InputPreview = meta.InputPreview
				it.OutputPreview = meta.OutputPreview
				it.AssetID = meta.AssetID
				it.AssetVersionID = meta.AssetVersionID
				it.Files = meta.Files
			}
		}
		if it.Title == "" {
			it.Title = it.IdempotencyKey
		}
		if !projSet[it.ProjectID] {
			projSet[it.ProjectID] = true
			projects = append(projects, it.ProjectID)
		}
		if wantProject != "" && it.ProjectID != wantProject {
			continue
		}
		if wantRoute != "" && it.Route != wantRoute {
			continue
		}
		bucket := it.State
		if bucket == "acquiring" || bucket == "validating" {
			bucket = "running"
		} else if bucket == "cancelling" {
			bucket = "cancelled"
		}
		counts[bucket]++
		if (bucket == "queued" || bucket == "running") && it.UpdatedAt.Before(staleCutoff) {
			counts["stale"]++
		}
		if wantStatus != "" && bucket != wantStatus && it.State != wantStatus {
			continue
		}
		if q != "" {
			hay := strings.ToLower(it.JobID + " " + it.ProjectID + " " + it.Title + " " + it.IdempotencyKey + " " + it.Stage + " " + it.Route)
			if !strings.Contains(hay, q) {
				continue
			}
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return map[string]any{
		"items":    items,
		"total":    len(items),
		"counts":   counts,
		"projects": projects,
	}, nil
}

type reconstructCleanupRequest struct {
	Project        string `json:"project_id"`
	CleanStale     bool   `json:"clean_stale"`
	CleanFailed    bool   `json:"clean_failed"`
	CleanCancelled bool   `json:"clean_cancelled"`
}

func (s *Service) reconstructCleanup(ctx context.Context, p Principal, r reconstructCleanupRequest) (any, error) {
	if !r.CleanStale && !r.CleanFailed && !r.CleanCancelled {
		return map[string]any{"deleted": 0}, nil
	}
	conds := []string{}
	if r.CleanStale {
		conds = append(conds, `(state IN ('queued','acquiring','running','validating','cancelling') AND updated_at < now() - interval '30 minutes')`)
	}
	if r.CleanFailed {
		conds = append(conds, `state = 'failed'`)
	}
	if r.CleanCancelled {
		conds = append(conds, `state = 'cancelled'`)
	}
	query := `DELETE FROM studio.world_reconstruct_jobs WHERE organization_id=$1 AND (` + strings.Join(conds, " OR ") + `)`
	args := []any{p.OrganizationID}
	proj := strings.TrimSpace(r.Project)
	if proj != "" && proj != "all" {
		query += ` AND project_id=$2`
		args = append(args, proj)
	}
	tag, err := s.db.Exec(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return map[string]any{"deleted": tag.RowsAffected()}, nil
}

func (s *Service) reconstructDelete(ctx context.Context, p Principal, id string) (any, error) {
	if !ValidID(id) {
		return nil, ErrInvalid
	}
	tag, err := s.db.Exec(ctx, `DELETE FROM studio.world_reconstruct_jobs WHERE organization_id=$1 AND job_id=$2`, p.OrganizationID, id)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrNotFound
	}
	return map[string]any{"deleted": 1, "job_id": id}, nil
}

func visibleProjectError(err error) error {
	if errors.Is(err, ErrForbidden) || errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func validJobKey(key string) bool {
	return len(key) > 0 && len(key) <= 256 && strings.TrimSpace(key) == key
}
func (r reconstructRequest) validate() error {
	if !validJobKey(r.Key) {
		return ErrInvalid
	}
	return r.validateSource()
}
func (r reconstructRequest) validateSource() error {
	if !ValidID(r.Project) || !ValidID(r.Prior) || len(r.Inputs) == 0 || len(r.Inputs) > MaxFiles {
		return ErrInvalid
	}
	switch r.Route {
	case "route_a", "route_b", "route_c", "route_d":
	default:
		return ErrInvalid
	}
	seen := map[string]bool{}
	for _, id := range r.Inputs {
		if !ValidID(id) || seen[id] {
			return ErrInvalid
		}
		seen[id] = true
	}
	return nil
}

func (s *Service) checkReconstructionSource(ctx context.Context, p Principal, r reconstructRequest) error {
	if err := r.validateSource(); err != nil {
		return err
	}
	source, err := s.projects.Open(ctx, p, r.Project, r.Prior)
	if err != nil {
		return visibleProjectError(err)
	}
	if !source.writable {
		return ErrNotFound
	}
	files := map[string]bool{}
	for _, f := range source.Manifest.Files {
		files[f.ID] = true
	}
	for _, id := range r.Inputs {
		if !files[id] {
			return ErrNotFound
		}
	}
	return nil
}

func (s *Service) reconstruct(ctx context.Context, p Principal, r reconstructRequest) (any, error) {
	if !validJobKey(r.Key) {
		return nil, ErrInvalid
	}
	if err := s.checkReconstructionSource(ctx, p, r); err != nil {
		return nil, err
	}
	data, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(data)
	var status reconstructionStatus
	err = s.db.QueryRow(ctx, `INSERT INTO studio.world_reconstruct_jobs AS j
 (organization_id,project_id,job_id,prior_revision_id,route,input_file_ids,idempotency_key,input_digest)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8)
 ON CONFLICT(organization_id,project_id,idempotency_key) DO UPDATE SET input_digest=excluded.input_digest
 WHERE j.input_digest=excluded.input_digest RETURNING job_id,state,stage,attempt,updated_at`,
		p.OrganizationID, r.Project, newID(), r.Prior, r.Route, r.Inputs, r.Key, hex.EncodeToString(digest[:])).Scan(&status.ID, &status.State, &status.Stage, &status.Attempt, &status.Updated)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrIdempotency
	}
	return status, err
}

func (s *Service) reconstructJob(ctx context.Context, p Principal, id, action, expected, key string) (any, error) {
	if !ValidID(id) || (action == "publish" && (!ValidID(expected) || !validJobKey(key))) {
		return nil, ErrInvalid
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var project, prior, route, digest, savedKey, savedExpected string
	var result json.RawMessage
	status := reconstructionStatus{ID: id}
	err = tx.QueryRow(ctx, `SELECT project_id,prior_revision_id,route,input_digest,state,stage,attempt,updated_at,result_json,
 coalesce(published_revision_id,''),coalesce(publish_key,''),coalesce(publish_expected,'')
 FROM studio.world_reconstruct_jobs WHERE organization_id=$1 AND job_id=$2 FOR UPDATE`, p.OrganizationID, id).Scan(&project, &prior, &route, &digest, &status.State, &status.Stage, &status.Attempt, &status.Updated, &result, &status.Revision, &savedKey, &savedExpected)
	if err != nil {
		return nil, visibleProjectError(err)
	}
	source, err := s.projects.Open(ctx, p, project, prior)
	if err != nil {
		return nil, visibleProjectError(err)
	}
	if (action == "cancel" || action == "publish") && !source.writable {
		return nil, ErrNotFound
	}
	switch action {
	case "status":
		return status, nil
	case "cancel":
		switch status.State {
		case "queued", "acquiring", "running", "validating":
			err = tx.QueryRow(ctx, `UPDATE studio.world_reconstruct_jobs SET state='cancelling' WHERE job_id=$1 RETURNING state,updated_at`, id).Scan(&status.State, &status.Updated)
			if err != nil {
				return nil, err
			}
		}
		return status, tx.Commit(ctx)
	case "result", "publish":
		if status.State != "succeeded" {
			return nil, errJobNotReady
		}
	default:
		return nil, ErrInvalid
	}
	if action == "result" {
		return map[string]any{"job_id": id, "route": route, "input_digest": digest, "result": result}, nil
	}
	if savedKey != "" && (savedKey != key || savedExpected != expected) {
		return nil, ErrIdempotency
	}
	if status.Revision != "" {
		return status, nil
	}
	var candidate reconstructionCandidate
	if err = json.Unmarshal(result, &candidate); err != nil {
		return nil, ErrInvalid
	}
	updates, err := candidate.updates()
	if err != nil {
		return nil, err
	}
	client, ok := s.projects.(*ProjectClient)
	if !ok {
		return nil, ErrDependency
	}
	if savedKey == "" && source.HeadRevisionID != expected {
		return nil, ErrConflict
	}
	if savedKey == "" {
		_, err = tx.Exec(ctx, `UPDATE studio.world_reconstruct_jobs SET publish_key=$2,publish_expected=$3 WHERE job_id=$1`, id, key, expected)
		var constraint *pgconn.PgError
		if errors.As(err, &constraint) && constraint.Code == "23505" {
			return nil, ErrIdempotency
		}
		if err != nil {
			return nil, err
		}
	}
	// Reserve a stable Project commit before the network call. A lost response
	// can then be replayed using the same immutable request and commit ID.
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	for _, f := range candidate.Files {
		access := Access{ProjectID: project, RevisionID: prior}
		downloader, ok := s.content.(analysisDownloader)
		if !ok {
			return nil, ErrDependency
		}
		meta, err := s.content.Metadata(ctx, p, f.Content, access)
		if err != nil {
			return nil, visibleProjectError(err)
		}
		if meta.Size != f.Size || meta.SHA256 != f.SHA256 {
			return nil, ErrInvalid
		}
		hash := sha256.New()
		err = downloader.Download(ctx, p, f.Content, access, hash, f.Size)
		if err != nil {
			return nil, visibleProjectError(err)
		}
		if hex.EncodeToString(hash.Sum(nil)) != f.SHA256 {
			return nil, ErrInvalid
		}
	}
	raw, err := client.call(ctx, p, "commit", CommitRequest{ProjectID: project, ExpectedRevisionID: expected, CommitID: id, Changes: &Changes{UpsertFiles: &updates}})
	if err != nil {
		return nil, visibleProjectError(err)
	}
	var receipt Result
	if json.Unmarshal(raw, &receipt) != nil || receipt.ProjectID != project || !ValidID(receipt.RevisionID) {
		return nil, ErrDependency
	}
	err = s.db.QueryRow(ctx, `UPDATE studio.world_reconstruct_jobs SET published_revision_id=$2 WHERE job_id=$1 AND (published_revision_id IS NULL OR published_revision_id=$2) RETURNING published_revision_id,updated_at`, id, receipt.RevisionID).Scan(&status.Revision, &status.Updated)
	return status, err
}

type reconstructionFile struct {
	File
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}
type reconstructionCandidate struct {
	Schema string               `json:"schema_version"`
	Files  []reconstructionFile `json:"files"`
	Audit  struct {
		SPZ       bool `json:"spz_decodable"`
		Geometry  bool `json:"glb_geometry"`
		Materials bool `json:"glb_materials"`
		UV0       bool `json:"uv0"`
		UV1       bool `json:"uv1"`
		Cameras   bool `json:"camera_registration"`
	} `json:"audit"`
}

func (c reconstructionCandidate) updates() ([]FileUpdate, error) {
	a := c.Audit
	if c.Schema != "1.2" || !a.SPZ || !a.Geometry || !a.Materials || !a.UV0 || !a.UV1 || !a.Cameras {
		return nil, ErrInvalid
	}
	if len(c.Files) > 32 {
		return nil, errPackageSize
	}
	seen, ids := map[string]bool{}, map[string]bool{}
	var total int64
	updates := make([]FileUpdate, 0, len(c.Files))
	for _, f := range c.Files {
		if PortablePath(f.Path) != nil || seen[strings.ToLower(f.Path)] || !ValidID(f.ID) || ids[f.ID] || !f.Content.Valid() || f.Size <= 0 {
			return nil, ErrInvalid
		}
		hash, err := hex.DecodeString(f.SHA256)
		if err != nil || len(hash) != 32 || strings.ToLower(f.SHA256) != f.SHA256 {
			return nil, ErrInvalid
		}
		switch path.Ext(f.Path) {
		case ".spz":
			if f.Size > 128<<20 {
				return nil, errPackageSize
			}
		case ".glb", ".json", ".gltf", ".png", ".jpg":
		default:
			return nil, ErrInvalid
		}
		if f.Size > (160<<20)-total {
			return nil, errPackageSize
		}
		total += f.Size
		seen[strings.ToLower(f.Path)] = true
		ids[f.ID] = true
		updates = append(updates, FileUpdate{ID: f.ID, Path: f.Path, Role: f.Role, Content: &f.Content})
	}
	if !seen["scene.glb"] || !seen["scene.spz"] {
		return nil, ErrInvalid
	}
	return updates, nil
}
