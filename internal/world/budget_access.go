package world

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/verdantflarehub/verdantflare-app-world/internal/analysis"
)

// Read only the minimum metadata needed to authorize a quote. In particular,
// do not use job_status (locks), stage.status (keepalive) or retry (writes).
func (s *Service) worldBudget(ctx context.Context, p Principal, r budgetRequest) (worldQuote, error) {
	if !p.Valid() {
		return worldQuote{}, ErrForbidden
	}
	q, err := estimateWorld(r)
	if err != nil {
		return worldQuote{}, err
	}
	if err = s.quoteAccess(ctx, p, r, &q); err != nil {
		return worldQuote{}, err
	}
	s.applyLocalGPU(ctx, r, &q)
	return q, nil
}
func (s *Service) quoteAccess(ctx context.Context, p Principal, r budgetRequest, q *worldQuote) error {
	a := r.Arguments
	id := func(key string) string { v, _ := a[key].(string); return v }
	if strings.HasPrefix(r.Tool, "world.stage.") {
		return s.quoteStage(ctx, p, r, q)
	}
	if r.Tool == "world.analyze" {
		return s.quoteAnalysis(ctx, p, a, q)
	}
	if asset := id("asset_id"); asset != "" {
		role, err := assetRole(ctx, s.db, p, asset)
		if err != nil {
			return err
		}
		if (r.Tool == "world.grant" || r.Tool == "world.revoke") && role != "owner" {
			return ErrForbidden
		}
		if r.Tool == "world.register" && role != "owner" && role != "editor" {
			return ErrForbidden
		}
	}
	switch r.Tool {
	case "world.get":
		// assetRole above must precede version lookup to avoid disclosing
		// whether another caller's version exists.
		asset := id("asset_id")
		manifest, ref, err := assetVersion(ctx, s.db, p.OrganizationID, asset, id("asset_version_id"))
		if err != nil {
			return err
		}
		if !ref.Valid() || manifest.AssetID != asset || !tokenPattern.MatchString(manifest.AssetType) {
			return ErrNotReady
		}
		q.Basis["asset_type"] = manifest.AssetType
	case "world.register":
		if src := id("source_project_id"); src != "" {
			_, err := s.projects.Open(ctx, p, src, id("source_revision_id"))
			if err != nil {
				return visibleProjectError(err)
			}
		} else {
			_, _, err := draftOwner(ctx, s.db, p, id("source_draft_id"))
			return err
		}
	case "world.review_open", "world.review_append":
		target, _ := a["target_locator"].(map[string]any)
		asset, _ := target["asset_id"].(string)
		_, err := assetRole(ctx, s.db, p, asset)
		return err
	case "world.draft":
		if id("mode") == "resolve_reference" {
			var ref DraftSourceRef
			raw, _ := json.Marshal(a["reference"])
			if json.Unmarshal(raw, &ref) != nil {
				return invalidQuote("arguments.reference")
			}
			// Authorize the file without reading any object body.
			ref.ObjectKey = ""
			_, err := s.resolvePackageReference(ctx, p, ref)
			return err
		}
		if draft := id("draft_id"); draft != "" {
			_, _, err := draftOwner(ctx, s.db, p, draft)
			return err
		}
		if id("mode") == "status" {
			_, err := loadDraftCommit(ctx, s.db, p, id("commit_id"))
			return err
		}
	case "world.reconstruct":
		data, _ := json.Marshal(a)
		var req reconstructRequest
		if json.Unmarshal(data, &req) != nil {
			return ErrInvalid
		}
		return s.checkReconstructionSource(ctx, p, req)
	case "world.job_status", "world.job_cancel", "world.job_result", "world.publish":
		var project, prior string
		err := s.db.QueryRow(ctx, "SELECT project_id, prior_revision_id FROM studio.world_reconstruct_jobs WHERE organization_id=$1 AND job_id=$2", p.OrganizationID, id("job_id")).Scan(&project, &prior)
		if err != nil {
			return visibleProjectError(err)
		}
		src, err := s.projects.Open(ctx, p, project, prior)
		if err != nil {
			return visibleProjectError(err)
		}
		if (r.Tool == "world.job_cancel" || r.Tool == "world.publish") && !src.writable {
			return ErrNotFound
		}
	}
	return nil
}
func (s *Service) quoteAnalysis(ctx context.Context, p Principal, a map[string]any, q *worldQuote) error {
	data, _ := json.Marshal(a)
	var req AnalyzeRequest
	if json.Unmarshal(data, &req) != nil {
		return ErrInvalid
	}
	store := analysis.PGStore{DB: s.db}
	switch req.Mode {
	case "submit":
		if req.Source == nil || analysis.ValidatePromptTargets(req.PromptTargets) != nil {
			return invalidQuote("arguments.prompt_targets")
		}
		_, v, err := s.analysisSource(ctx, p, *req.Source)
		if err != nil {
			return err
		}
		q.Basis["mime"], q.Basis["size_bytes"] = v.MIME, v.Size
		caps, err := s.analysisAvailability(ctx, p)
		if err == nil && caps.Enabled && !slices.Contains(caps.Models, req.ModelID) {
			return invalidQuote("arguments.model_id")
		}
		if err == nil && caps.Enabled && slices.Contains(caps.InputMIME, v.MIME) {
			return s.quoteKnownSource(ctx, p, req, v, q)
		}
	case "get", "retry":
		row, err := store.Submission(ctx, p.OrganizationID, p.SubjectID, req.TaskID)
		if err != nil {
			return analysisAPIError(err)
		}
		frozen, err := storedAnalysisRequest(row)
		if err != nil {
			return err
		}
		if req.Mode == "get" {
			_, _, err = draftOwner(ctx, s.db, p, row.DraftID)
			return err
		}
		_, v, err := s.analysisSource(ctx, p, *frozen.Source)
		if err != nil {
			return err
		}
		task, err := store.Task(ctx, p.OrganizationID, p.SubjectID, req.TaskID)
		if err != nil {
			return analysisAPIError(err)
		}
		if task.DraftID != row.DraftID || task.RevisionID != row.RevisionID || task.FileID != row.FileID || v.SHA256 != row.SourceHash {
			return ErrNotReady
		}
		q.Basis["mime"], q.Basis["model_id"] = v.MIME, frozen.ModelID
		// A full plan is not the set of failed steps. Never bill a retry as a full run.
		q.Basis["original_observation_count"] = len(task.Plan.Steps)
	}
	return nil
}
func (s *Service) quoteStage(ctx context.Context, p Principal, r budgetRequest, q *worldQuote) error {
	a := r.Arguments
	project, _ := a["project_id"].(string)
	revision, _ := a["set_revision_id"].(string)
	var err error
	var start, end int64
	switch r.Tool {
	case "world.stage.list":
		return nil
	case "world.stage.open":
	case "world.stage.replay_render", "world.stage.replay_status":
		key := a["take_id"]
		condition := "t.take_id=$3"
		if r.Tool == "world.stage.replay_status" {
			key = a["replay_job_id"]
			condition = "t.take_id=(SELECT take_id FROM studio.world_stage_replays WHERE organization_id=$1 AND project_id=$2 AND replay_job_id=$3)"
		}
		err = s.db.QueryRow(ctx, "SELECT s.set_revision_id,t.start_frame,t.end_frame FROM studio.world_stage_takes t JOIN studio.world_stage_sessions s USING(organization_id,project_id,session_id) WHERE t.organization_id=$1 AND t.project_id=$2 AND "+condition, p.OrganizationID, project, key).Scan(&revision, &start, &end)
		q.Basis["frame_count"] = uint64(end-start) + 1
	default:
		var actual string
		err = s.db.QueryRow(ctx, "SELECT project_id,set_revision_id FROM studio.world_stage_sessions WHERE organization_id=$1 AND session_id=$2", p.OrganizationID, a["session_id"]).Scan(&actual, &revision)
		if err == nil && project != "" && project != actual {
			return ErrNotFound
		}
		project = actual
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	src, err := s.projects.Open(ctx, p, project, revision)
	if err != nil {
		return visibleProjectError(err)
	}
	if r.Tool != "world.stage.status" && r.Tool != "world.stage.replay_status" && !src.writable {
		return ErrNotFound
	}
	return nil
}

type observationEstimator interface {
	QuoteObservations(context.Context, string, string, analysis.Source) (analysis.ObservationQuote, error)
}

// Media metadata alone does not attest duration or the presence of audio.
// Reuse only a verified plan bound to this owner and this exact revision.
func (s *Service) quoteKnownSource(ctx context.Context, p Principal, r AnalyzeRequest, v ContentVersion, q *worldQuote) error {
	var id string
	err := s.db.QueryRow(ctx, `SELECT task_id::text FROM studio.world_analysis_tasks
 WHERE organization_id=$1 AND owner_id=$2 AND draft_id=$3 AND revision_id=$4 AND file_id=$5
 ORDER BY task_id DESC LIMIT 1`, p.OrganizationID, p.SubjectID, r.Source.DraftID, r.Source.RevisionID, r.Source.FileID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	task, err := (analysis.PGStore{DB: s.db}).Task(ctx, p.OrganizationID, p.SubjectID, id)
	if err != nil {
		return analysisAPIError(err)
	}
	source := task.Plan.Source
	if source.SHA256 != v.SHA256 {
		return ErrNotReady
	}
	q.Basis["duration_ms"] = source.DurationMS
	q.Basis["observation_count"] = len(task.Plan.Steps)
	q.unknown("google", "USD", "Observation price and downstream association, prompt and result batches are unknown.")
	reader, ok := s.analysis.Channel.(observationEstimator)
	if !ok {
		return nil
	}
	cost, err := reader.QuoteObservations(ctx, p.OrganizationID, r.ModelID, source)
	if errors.Is(err, analysis.ErrQuoteForbidden) {
		return ErrForbidden
	}
	if err != nil || cost.Visual+cost.Audio != len(task.Plan.Steps) {
		return nil
	}
	q.applyObservationQuote(cost)
	return nil
}

func (q *worldQuote) applyObservationQuote(cost analysis.ObservationQuote) {
	q.Basis["visual_steps"], q.Basis["audio_steps"] = cost.Visual, cost.Audio
	if cost.AmountUSD == nil {
		// Never relay arbitrary channel diagnostics or mistake an unknown for zero.
		switch cost.Reason {
		case "rate_unknown", "price_table_expired", "estimate_unavailable":
			reason := cost.Reason + ": Google observation cost is unknown. Association, prompt and result batches remain unknown."
			q.Reason = &reason
		}
		return
	}
	// Basis labels the observation subtotal. Count it only once, in items.
	subtotal := quoteItem{"google", "USD", cost.AmountUSD}
	q.Basis["observation_subtotal"] = subtotal
	q.Items = []quoteItem{subtotal, {"google", "USD", nil}}
	q.Status = "partial"
	reason := "Only observations are priced. Association, prompt and result batches remain unknown."
	q.Reason = &reason
}
