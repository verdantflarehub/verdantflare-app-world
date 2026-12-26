//go:build integration

package migrations

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/verdantflarehub/verdantflare-app-world/internal/testdb"
)

func TestOptionalBudgetUpgrade(t *testing.T) {
	ctx := t.Context()
	db := testdb.New(t)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	read := func(sql string) string {
		t.Helper()
		var value string
		if err := db.QueryRow(ctx, sql).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	base, digest, err := schema()
	if err != nil {
		t.Fatal(err)
	}
	exec("CREATE SCHEMA studio; CREATE TABLE studio.world_schema_history(version integer PRIMARY KEY,digest text NOT NULL);" + base)
	exec("INSERT INTO studio.world_schema_history VALUES(1,$1)", digest)
	for _, step := range gateSteps {
		if step.version > 32 {
			break
		}
		exec(step.sql)
		exec("INSERT INTO studio.world_schema_history VALUES($1,$2)", step.version, step.digest)
	}
	const id = "01900000-0000-7000-8000-000000000001"
	const next = "01900000-0000-7000-8000-000000000002"
	exec("UPDATE studio.world_handoff SET state='active'")
	exec("INSERT INTO studio.world_drafts(draft_id,organization_id,owner_id,purpose,name,subjects) VALUES($1,$1,$1,'collection','Admission','[]')", id)
	exec("INSERT INTO studio.world_draft_commits(organization_id,created_by,commit_id,draft_id,request_sha256,revision_id,plan) VALUES($1,$1,$1,$1,repeat('a',64),$1,'{}')", id)
	exec("INSERT INTO studio.world_draft_revisions(revision_id,organization_id,draft_id,manifest_ref,manifest_json,created_by,commit_id) VALUES($1,$1,$1,'{}','{}',$1,$1)", id)
	prepare := func(task, request, limit string) {
		t.Helper()
		exec(`INSERT INTO studio.world_analysis_requests(organization_id,owner_id,task_id,draft_id,revision_id,file_id,source_sha256,request_sha256,request,pipeline_version)
 VALUES($1,$1,$2,$1,$1,$1,repeat('a',64),repeat('b',64),$3,2)`, id, task, request)
		exec("UPDATE studio.world_analysis_requests SET state='preparing' WHERE task_id=$1", task)
		exec(`INSERT INTO studio.world_analysis_tasks(organization_id,owner_id,task_id,draft_id,revision_id,file_id,request_sha256,plan,include_typed_results,save_learning,total_budget,pipeline_version)
 VALUES($1,$1,$2,$1,$1,$1,repeat('b',64),'{"steps":[{"key":"visual-0-1"}]}',true,true,$3,2)`, id, task, limit)
	}
	const queue = "UPDATE studio.world_analysis_requests SET state='queued' WHERE task_id=$1"
	prepare(id, `{"budget_limit":"2"}`, "2")
	exec(queue, id)
	exec("INSERT INTO studio.world_analysis_schedule(organization_id,owner_id,task_id,last_error_code) VALUES($1,$1,$1,'budget_exhausted')", id)
	exec("UPDATE studio.world_handoff SET state='closed'")
	const data = `SELECT jsonb_build_array(
 (SELECT to_jsonb(r) FROM studio.world_analysis_requests r),
 (SELECT to_jsonb(t) FROM studio.world_analysis_tasks t),
 (SELECT to_jsonb(s) FROM studio.world_analysis_schedule s),
 (SELECT to_jsonb(h) FROM studio.world_handoff h),
 (SELECT jsonb_agg(to_jsonb(v) ORDER BY version) FROM studio.world_schema_history v WHERE version<=32))::text`
	const guards = `SELECT pg_get_functiondef('studio.world_analysis_request_guard()'::regprocedure)
 ||pg_get_functiondef('studio.world_analysis_prompt_diagnostic_guard()'::regprocedure)`
	before, previous := read(data), read(guards)
	// Fail after both function replacements but before recording migration 33.
	exec("ALTER TABLE studio.world_schema_history ADD CONSTRAINT fail_33 CHECK(version<>33)")
	err = UpgradeGates(ctx, db)
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.ConstraintName != "fail_33" {
		t.Fatal("unexpected upgrade result", err)
	}
	if read(guards) != previous || read(data) != before || read("SELECT count(*)::text FROM studio.world_schema_history") != "32" {
		t.Fatal("partial migration survived rollback")
	}
	exec("ALTER TABLE studio.world_schema_history DROP CONSTRAINT fail_33")
	for i := 0; i < 2; i++ {
		if err := UpgradeGates(ctx, db); err != nil {
			t.Fatal(err)
		}
		if err := Check(ctx, db); err != nil {
			t.Fatal(err)
		}
		if read(data) != before || read(guards) == previous {
			t.Fatal("legacy rows changed or guards not upgraded")
		}
	}
	exec("UPDATE studio.world_handoff SET state='active'")
	prepare(next, `{}`, "")
	exec(queue, next)
	if read("SELECT count(*)::text FROM studio.world_analysis_requests WHERE state='queued'") != "2" {
		t.Fatal("admission count")
	}
	if _, err := db.Exec(ctx, "UPDATE studio.world_analysis_requests SET request='{}' WHERE task_id=$1", id); err == nil {
		t.Fatal("legacy request mutable")
	}
	const mismatch = "01900000-0000-7000-8000-000000000003"
	prepare(mismatch, `{"budget_limit":"2"}`, "1")
	if _, err := db.Exec(ctx, queue, mismatch); !errors.As(err, &pg) || pg.Message != "admission requires complete task" {
		t.Fatal("inconsistent frozen budget accepted or unexpected error", err)
	}
}
