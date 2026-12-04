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
	if !ValidID(r.Project) || !ValidID(r.Prior) || !validJobKey(r.Key) || len(r.Inputs) == 0 || len(r.Inputs) > MaxFiles {
		return ErrInvalid
	}
	switch r.Route {
	case "route_a", "route_b", "route_c":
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

func (s *Service) reconstruct(ctx context.Context, p Principal, r reconstructRequest) (any, error) {
	if err := r.validate(); err != nil {
		return nil, err
	}
	source, err := s.projects.Open(ctx, p, r.Project, r.Prior)
	if err != nil {
		return nil, visibleProjectError(err)
	}
	if !source.writable {
		return nil, ErrNotFound
	}
	files := map[string]bool{}
	for _, f := range source.Manifest.Files {
		files[f.ID] = true
	}
	for _, id := range r.Inputs {
		if !files[id] {
			return nil, ErrNotFound
		}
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
