package world

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/verdantflarehub/verdantflare-app-world/internal/strictjson"
)

type transferTarget struct {
	Kind     string `json:"kind"`
	Asset    string `json:"asset_id,omitempty"`
	Version  string `json:"asset_version_id,omitempty"`
	Draft    string `json:"draft_id,omitempty"`
	Revision string `json:"draft_revision_id,omitempty"`
}
type transferRequest struct {
	Action string         `json:"action"`
	Target transferTarget `json:"target"`
	Ref    ContentRef     `json:"content_ref"`
}

func (r transferRequest) valid() bool {
	t := r.Target
	if r.Action != "read" || !r.Ref.Valid() {
		return false
	}
	switch t.Kind {
	case "world_asset":
		return ValidID(t.Asset) && ValidID(t.Version) && t.Draft == "" && t.Revision == ""
	case "world_draft":
		return ValidID(t.Draft) && ValidID(t.Revision) && t.Asset == "" && t.Version == ""
	}
	return false
}

func (s *Service) serveTransfer(w http.ResponseWriter, r *http.Request, p Principal) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	fail := func(status int, code string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": code})
	}
	var input transferRequest
	if len(r.Header.Values("Cookie")) != 0 || strictjson.Decode(r.Body, 16<<10, &input) != nil || !input.valid() {
		fail(400, "invalid_argument")
		return
	}
	revision, err := s.transferRevision(ctx, p, input)
	if err != nil {
		if errors.Is(err, ErrForbidden) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrNotReady) {
			fail(403, "forbidden")
		} else {
			fail(503, "dependency_unavailable")
		}
		return
	}
	_ = json.NewEncoder(w).Encode(struct {
		transferRequest
		Allowed  bool   `json:"allowed"`
		Revision string `json:"authorization_revision"`
	}{input, true, revision})
}

// All facts, including changes pending revocation, must come from one snapshot.
func (s *Service) transferRevision(ctx context.Context, p Principal, r transferRequest) (string, error) {
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	snapshot := transferSnapshot{tx: tx, p: p, seen: map[WorldGetRequest]int{}, facts: []any{p.OrganizationID, p.SubjectID, r}}
	t := r.Target
	if t.Kind == "world_asset" {
		err = snapshot.asset(ctx, WorldGetRequest{AssetID: t.Asset, VersionID: t.Version}, 0, &r.Ref)
		if err != nil {
			return "", err
		}
	} else {
		life, _, err := readDraftLifecycle(ctx, tx, p, t.Draft, false)
		if err != nil {
			return "", err
		}
		if life.State != "active" {
			return "", ErrForbidden
		}
		d, err := draftRevision(ctx, tx, p, t.Draft, t.Revision)
		if err != nil {
			return "", err
		}
		if !directTransfer(r.Ref, d.ManifestRef, d.Manifest.Files) {
			return "", ErrForbidden
		}
		snapshot.facts = append(snapshot.facts, life, d.ManifestRef)
		if err = snapshot.dependencies(ctx, d.Manifest.AssetRefs, 0); err != nil {
			return "", err
		}
	}
	hash, err := digest(snapshot.facts)
	if err != nil {
		return "", err
	}
	if err = tx.Commit(ctx); err != nil {
		return "", err
	}
	return hash, ctx.Err()
}

func directTransfer(want, manifest ContentRef, files []File) bool {
	if want == manifest {
		return true
	}
	for _, f := range files {
		if f.Content == want {
			return true
		}
	}
	return false
}

type transferSnapshot struct {
	tx    pgx.Tx
	p     Principal
	seen  map[WorldGetRequest]int
	facts []any
}

func (s *transferSnapshot) dependencies(ctx context.Context, refs []AssetRef, depth int) error {
	for _, a := range refs {
		if err := s.asset(ctx, WorldGetRequest{AssetID: a.AssetID, VersionID: a.VersionID}, depth, nil); err != nil {
			return err
		}
	}
	return nil
}
func (s *transferSnapshot) asset(ctx context.Context, k WorldGetRequest, depth int, root *ContentRef) error {
	if depth > 32 {
		return ErrForbidden
	}
	// A negative depth marks the active path. Revisit shared nodes only when
	// reached by a longer path so the depth bound holds for every branch.
	if prior, ok := s.seen[k]; ok {
		if prior < 0 {
			return ErrForbidden
		}
		if prior >= depth {
			return nil
		}
	}
	s.seen[k] = -1
	if len(s.seen) > 10000 {
		return ErrForbidden
	}
	var holder, role string
	var personal, grant int64
	var blocked bool
	err := s.tx.QueryRow(ctx, `SELECT g.subject_id::text,g.role,coalesce(u.epoch,0),coalesce(b.epoch,0),
coalesce(u.blocked,false) OR coalesce(b.blocked,false)
FROM studio.world_asset_grants g
LEFT JOIN studio.world_coord_barriers u ON u.organization_id=g.organization_id AND u.resource_id=g.asset_id AND u.subject_id=$3
LEFT JOIN studio.world_coord_barriers b ON b.organization_id=g.organization_id AND b.resource_id=g.asset_id AND b.subject_id=g.subject_id
WHERE g.organization_id=$1 AND g.asset_id=$2 AND (g.subject_id=$3 OR (g.subject_id=$1 AND g.role='reader'))
ORDER BY (g.subject_id=$3) DESC LIMIT 1`, s.p.OrganizationID, k.AssetID, s.p.SubjectID).Scan(&holder, &role, &personal, &grant, &blocked)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrForbidden
	}
	if err != nil {
		return err
	}
	if blocked || (role != "reader" && role != "owner" && role != "editor") {
		return ErrForbidden
	}
	m, ref, err := assetVersion(ctx, s.tx, s.p.OrganizationID, k.AssetID, k.VersionID)
	if err != nil {
		return err
	}
	if m.AssetID != k.AssetID || m.Validate() != nil || !ref.Valid() || (root != nil && !directTransfer(*root, ref, m.Files)) {
		return ErrForbidden
	}
	s.facts = append(s.facts, k, ref, holder, role, personal, grant)
	if err = s.dependencies(ctx, m.DependsOn, depth+1); err != nil {
		return err
	}
	s.seen[k] = depth
	return nil
}
