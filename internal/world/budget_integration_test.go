//go:build integration

package world

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/verdantflarehub/verdantflare-app-world/internal/analysis"
)

func TestBudgetReadOnlyAccess(t *testing.T) {
	svc, p, original, artifact := admissionFixture(t)
	ctx := t.Context()
	var args map[string]any
	data, _ := json.Marshal(original)
	json.Unmarshal(data, &args)
	delete(args, "task_id")
	req := budgetRequest{"world.analyze", args}
	for i := 0; i < 2; i++ {
		q, err := svc.worldBudget(ctx, p, req)
		if err != nil || q.Basis["mime"] != "video/mp4" || q.Status != "unknown" || q.Reason == nil || q.Items[0].Amount != nil {
			t.Fatal(q, err)
		}
	}
	other := p
	other.SubjectID = newID()
	if _, err := svc.worldBudget(ctx, other, req); err == nil {
		t.Fatal("foreign draft disclosed")
	}
	if artifact.downloads != 0 {
		t.Fatal("source downloaded")
	}
	ids, err := (analysis.PGStore{DB: svc.db}).SubmissionIDs(ctx, p.OrganizationID, p.SubjectID, "", 2)
	if err != nil || len(ids) != 0 {
		t.Fatal("quote created submission", err)
	}
	stage := budgetRequest{"world.stage.open", map[string]any{"project_id": newID(), "set_revision_id": newID()}}
	if _, err := svc.worldBudget(ctx, p, stage); !errors.Is(err, ErrNotFound) {
		t.Fatal("stage write access", err)
	}
	src := OpenResult{writable: true}
	file := newID()
	src.Manifest.Files = []File{{ID: file}}
	svc.projects = integrationProject{source: src}
	if q, err := svc.worldBudget(ctx, p, stage); err != nil || q.Status != "unknown" {
		t.Fatal(q, err)
	}
	reconstruct := budgetRequest{"world.reconstruct", map[string]any{"project_id": newID(), "route": "route_a", "prior_revision_id": newID(), "input_file_ids": []any{file}}}
	if q, err := svc.worldBudget(ctx, p, reconstruct); err != nil || q.Status != "unknown" {
		t.Fatal(q, err)
	}
	reconstruct.Arguments["input_file_ids"] = []any{newID()}
	if _, err := svc.worldBudget(ctx, p, reconstruct); !errors.Is(err, ErrNotFound) {
		t.Fatal("unbound input", err)
	}
	var n int
	if err := svc.db.QueryRow(ctx, "SELECT (SELECT count(*) FROM studio.world_stage_sessions)+(SELECT count(*) FROM studio.world_reconstruct_jobs)").Scan(&n); err != nil || n != 0 {
		t.Fatal("created session or job", n, err)
	}
}

type quoteChannel struct {
	AnalysisCapabilityReader
	calls int
}

func (c *quoteChannel) QuoteObservations(_ context.Context, _, _ string, src analysis.Source) (analysis.ObservationQuote, error) {
	c.calls++
	plan, err := analysis.PlanSource(src)
	amount := "0.12"
	return analysis.ObservationQuote{Visual: len(plan.Steps), AmountUSD: &amount}, err
}
func TestBudgetExistingSourceSubtotal(t *testing.T) {
	svc, p, r, artifact := admissionFixture(t)
	ctx := t.Context()
	task, requests := admissionFrozenTask(t, svc, p, r, 45000)
	if err := (analysis.PGStore{DB: svc.db}).Create(ctx, task, requests); err != nil {
		t.Fatal(err)
	}
	c := &quoteChannel{AnalysisCapabilityReader: svc.analysis.Channel}
	svc.analysis.Channel = c
	raw, _ := json.Marshal(r)
	var args map[string]any
	json.Unmarshal(raw, &args)
	delete(args, "task_id")
	req := budgetRequest{"world.analyze", args}
	q, err := svc.worldBudget(ctx, p, req)
	if err != nil || q.Status != "partial" || len(q.Items) != 2 || q.Items[0].Amount == nil ||
		*q.Items[0].Amount != "0.12" || q.Items[1].Amount != nil || !reflect.DeepEqual(q.Basis["observation_subtotal"], q.Items[0]) || q.Basis["duration_ms"] != int64(45000) {
		t.Fatal(q, err)
	}
	p.SubjectID = newID()
	if _, err = svc.worldBudget(ctx, p, req); err == nil || c.calls != 1 || artifact.downloads != 0 {
		t.Fatal("unauthorized estimate or download", err)
	}
}

// Use a service with no content client so any attempt to load the manifest
// or a domain document fails the test.
func TestBudgetFixedAssetAccess(t *testing.T) {
	svc, p, _, _ := admissionFixture(t)
	svc.content = nil
	ctx := t.Context()
	db := svc.db
	id, version, commit := newID(), newID(), newID()
	org, actor := p.OrganizationID, p.SubjectID
	if _, err := db.Exec(ctx, `INSERT INTO studio.world_assets(asset_id,organization_id,owner_id,asset_type,name,subjects) VALUES($1,$2,$3,'costume-reference','private','[]')`, id, org, actor); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO studio.world_asset_grants VALUES($1,$2,$3,'owner')`, org, id, actor); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO studio.world_commits(organization_id,asset_id,commit_id,created_by,request_sha256,version_id,plan) VALUES($1,$2,$3,$4,repeat('0',64),$5,'{}')`, org, id, commit, actor, version); err != nil {
		t.Fatal(err)
	}
	manifest := AssetManifest{AssetID: id, Name: "private", AssetType: "costume-reference"}
	ref := ContentRef{StoreID: newID(), ArtifactID: newID(), VersionID: newID()}
	if _, err := db.Exec(ctx, `INSERT INTO studio.world_asset_versions(version_id,organization_id,asset_id,source_project_id,source_revision_id,source_manifest_ref,manifest_ref,manifest_json,created_by,commit_id) VALUES($1,$2,$3,$4,$5,'{}',$6,$7,$8,$9)`, version, org, id, newID(), newID(), ref, manifest, actor, commit); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `UPDATE studio.world_assets SET head_version_id=$1 WHERE asset_id=$2`, version, id); err != nil {
		t.Fatal(err)
	}
	quote := func(caller Principal, ver string, want error) {
		t.Helper()
		q, err := svc.worldBudget(ctx, caller, budgetRequest{"world.get", map[string]any{"asset_id": id, "asset_version_id": ver}})
		if !errors.Is(err, want) {
			t.Errorf("got %v want %v", err, want)
			return
		}
		if err != nil {
			if q.Basis != nil {
				t.Error("denial disclosed asset")
			}
			return
		}
		if len(q.Basis) != 2 || q.Basis["count"] != 1 || q.Basis["asset_type"] != "costume-reference" || q.Status != "free" || len(q.Items) != 0 || q.Points != nil {
			t.Error("invalid fixed asset quote", q)
		}
	}
	quote(p, version, nil)
	quote(p, version, nil)
	quote(p, newID(), ErrNotFound)
	other := p
	other.SubjectID = newID()
	quote(other, version, ErrForbidden)
	quote(other, newID(), ErrForbidden)
	if _, err := db.Exec(ctx, `INSERT INTO studio.world_asset_grants VALUES($1,$2,$1,'reader')`, org, id); err != nil {
		t.Fatal(err)
	}
	quote(other, version, nil)
	if _, err := db.Exec(ctx, `DELETE FROM studio.world_asset_grants WHERE organization_id=$1 AND asset_id=$2 AND subject_id=$1`, org, id); err != nil {
		t.Fatal(err)
	}
	quote(other, version, ErrForbidden)
}
