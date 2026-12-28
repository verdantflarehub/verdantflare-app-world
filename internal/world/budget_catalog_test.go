package world

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestBudgetCatalog(t *testing.T) {
	type args = map[string]any
	id := newID()
	target := args{"kind": "world", "asset_id": id, "asset_version_id": newID()}
	scope := args{"kind": "full_target", "evidence_ids": []any{}, "camera_ids": []any{}, "region_ids": []any{}, "claims": []any{"full_set"}}
	patch := args{"enabled": true}
	submit := args{}
	if err := json.Unmarshal(marshalCatalogValue(t, analyzeFixture()), &submit); err != nil {
		t.Fatal(err)
	}
	delete(submit, "task_id")
	// Empty unit denotes a free operation. Omit execution keys from all quotes.
	cases := map[string]struct {
		input args
		unit  string
	}{
		"register":                {args{"source_project_id": id, "source_revision_id": newID(), "file_ids": []any{newID()}, "name": "sample", "asset_type": "set", "subjects": []any{"scene"}, "relation": "produced_in"}, ""},
		"get":                     {args{"asset_id": id, "asset_version_id": newID()}, ""},
		"list":                    {args{}, ""},
		"commit_status":           {args{"commit_id": id}, ""},
		"grant":                   {args{"asset_id": id, "role": "reader", "subject_id": newID()}, ""},
		"revoke":                  {args{"asset_id": id, "subject_id": newID()}, ""},
		"analyze":                 {submit, "USD"},
		"draft":                   {args{"mode": "list"}, ""},
		"review_open":             {args{"target_locator": target}, ""},
		"review_append":           {args{"target_locator": target, "expected_target_hash": strings.Repeat("a", 64), "expected_record_id": nil, "action": "comment", "scope": scope, "body": "private comment"}, ""},
		"review_status":           {args{"asset_id": id, "commit_id": newID()}, ""},
		"reconstruct":             {args{"project_id": id, "route": "route_a", "input_file_ids": []any{newID()}, "prior_revision_id": newID()}, "gpu_minutes"},
		"job_status":              {args{"job_id": id}, ""},
		"job_cancel":              {args{"job_id": id}, ""},
		"job_result":              {args{"job_id": id}, ""},
		"publish":                 {args{"job_id": id, "expected_revision_id": newID()}, ""},
		"stage.open":              {args{"project_id": id, "set_revision_id": newID()}, "gpu_minutes"},
		"stage.list":              {args{}, ""},
		"stage.status":            {args{"session_id": id}, ""},
		"stage.control_light":     {args{"session_id": id, "light_id": "key", "patch": patch}, ""},
		"stage.sequence_lights":   {args{"session_id": id, "duration_frames": 48, "cues": []any{args{"light_id": "key", "frame_offset": 0, "patch": patch}}}, "gpu_minutes"},
		"stage.set_camera":        {args{"session_id": id, "camera_id": "main"}, ""},
		"stage.enhancer.set":      {args{"session_id": id, "spec": args{"mode": "on", "passes": 1, "intensity": 1, "local_tone": 0, "local_structure": 0, "split_x": 0.5}}, "gpu_minutes"},
		"stage.record_take":       {args{"session_id": id, "start_frame": 2, "end_frame": 49}, "gpu_minutes"},
		"stage.close":             {args{"session_id": id}, ""},
		"stage.replay_render":     {args{"project_id": id, "take_id": newID()}, "gpu_minutes"},
		"stage.transfer_director": {args{"project_id": id, "session_id": newID(), "to_user_id": newID()}, ""},
		"stage.replay_status":     {args{"project_id": id, "replay_job_id": "rpl_" + strings.Repeat("b", 32)}, ""},
	}
	schemas, err := budgetSchemas()
	if err != nil || len(schemas) != len(cases) {
		t.Fatal(len(schemas), len(cases), err)
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tool := "world." + name
			req, err := decodeBudget(marshalCatalogValue(t, budgetRequest{tool, tc.input}))
			if err != nil {
				t.Fatal(err)
			}
			q, err := estimateWorld(req)
			if err != nil || q.Tool != tool || q.EstimatedAt.IsZero() || q.Points != nil || q.Items == nil {
				t.Fatal(q, err)
			}
			if tc.unit == "" {
				if q.Status != "free" || len(q.Items) != 0 || q.Reason != nil {
					t.Fatal(q)
				}
			} else if q.Status != "unknown" || len(q.Items) != 1 || q.Items[0].Unit != tc.unit || q.Items[0].Amount != nil || q.Reason == nil {
				t.Fatal(q)
			}
			raw := string(marshalCatalogValue(t, q))
			if strings.Contains(raw, id) || strings.Contains(raw, "private comment") {
				t.Fatal("quote exposed source data")
			}
			if name == "stage.record_take" || name == "stage.sequence_lights" {
				if string(marshalCatalogValue(t, q.Basis["frame_count"])) != "48" {
					t.Fatal(q.Basis)
				}
			}
			req.Arguments["budget_limit"] = nil
			if _, err = estimateWorld(req); err != budgetParameterError("budget_limit") {
				t.Fatal("legacy limit", err)
			}
		})
	}
}

func marshalCatalogValue(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
