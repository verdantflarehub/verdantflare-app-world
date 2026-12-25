//go:build integration

package world

import (
	"context"
	"encoding/json"
	"errors"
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
	if err != nil || q.Status != "partial" || q.Items[0].Amount != nil || q.Basis["observation_subtotal"] == nil || q.Basis["duration_ms"] != int64(45000) {
		t.Fatal(q, err)
	}
	p.SubjectID = newID()
	if _, err = svc.worldBudget(ctx, p, req); err == nil || c.calls != 1 || artifact.downloads != 0 {
		t.Fatal("unauthorized estimate or download", err)
	}
}
