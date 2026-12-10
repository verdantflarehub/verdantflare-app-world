//go:build integration

package migrations

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/verdantflarehub/verdantflare-app-world/internal/testdb"
)

func stageDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	db := testdb.New(t)
	if err := ApplyFresh(ctx, db, 21, 22); err != nil {
		t.Fatal("fresh migration failed:", err)
	}
	if err := ActivateFresh(ctx, db); err != nil {
		t.Fatal("fresh activation failed:", err)
	}
	return db
}

func insertStageSession(t *testing.T, db *pgxpool.Pool, org, project, session, key string) {
	t.Helper()
	ctx := context.Background()
	if _, err := db.Exec(ctx, "INSERT INTO studio.world_stage_runtime_slots(slot_id) VALUES('world-stage-ue5') ON CONFLICT DO NOTHING"); err != nil {
		t.Fatal(err)
	}
	_, err := db.Exec(ctx, `INSERT INTO studio.world_stage_sessions(organization_id,project_id,session_id,set_revision_id,idempotency_key,input_digest,requested_by,runtime_slot,run_nonce)
VALUES($1,$2,$3,'rev-1',$4,$5,'user-1','world-stage-ue5',$6)`, org, project, session, key, strings.Repeat("a", 64), strings.Repeat("n", 32))
	if err != nil {
		t.Fatal("insert session:", err)
	}
}

func expectReject(t *testing.T, err error, label string) {
	t.Helper()
	if err == nil {
		t.Fatal("database accepted", label)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatal(label, "unexpected non-database error:", err)
	}
}

func TestStageMigrationCatalogTriggersAreAlwaysEnabled(t *testing.T) {
	ctx := context.Background()
	db := stageDB(t)
	if err := Check(ctx, db); err != nil {
		t.Fatal("check rejected fresh 0030 schema:", err)
	}
	for _, table := range stageGatedTables {
		var enabled string
		var tgtype int
		if err := db.QueryRow(ctx, "SELECT tgenabled::text,tgtype FROM pg_trigger WHERE tgrelid=$1::regclass AND tgname='world_handoff_gate'", "studio."+table).Scan(&enabled, &tgtype); err != nil {
			t.Fatal("gate missing on", table, err)
		}
		if enabled != "A" || tgtype != 62 {
			t.Fatal("gate not ENABLE ALWAYS statement trigger on", table, enabled, tgtype)
		}
	}
	var fk int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM pg_constraint WHERE contype='f' AND conrelid='studio.world_stage_takes'::regclass AND confrelid='studio.world_stage_sessions'::regclass AND cardinality(conkey)=3`).Scan(&fk); err != nil || fk != 1 {
		t.Fatal("takes composite tenant foreign key missing", fk, err)
	}
}

func TestStageSessionTransitionsAreEnforcedByDatabase(t *testing.T) {
	ctx := context.Background()
	db := stageDB(t)
	insertStageSession(t, db, "org-a", "proj-a", "s-1", "k-1")
	update := func(sql string, args ...any) error {
		_, err := db.Exec(ctx, sql, args...)
		return err
	}
	expectReject(t, update("UPDATE studio.world_stage_sessions SET state='streaming' WHERE session_id='s-1'"), "queued -> streaming jump")
	expectReject(t, update("UPDATE studio.world_stage_sessions SET state='closed' WHERE session_id='s-1'"), "queued -> closed jump")
	expectReject(t, update("UPDATE studio.world_stage_sessions SET state='mystery' WHERE session_id='s-1'"), "unknown state")
	expectReject(t, update("UPDATE studio.world_stage_sessions SET project_id='proj-b' WHERE session_id='s-1'"), "tenant rewrite")
	if err := update("UPDATE studio.world_stage_sessions SET state='acquiring',resources_allocated=true WHERE session_id='s-1'"); err != nil {
		t.Fatal("queued -> acquiring rejected:", err)
	}
	expectReject(t, update("UPDATE studio.world_stage_sessions SET state='failed',never_allocated=false WHERE session_id='s-1'"), "allocated acquiring -> failed skipping sealing")
	expectReject(t, update("UPDATE studio.world_stage_sessions SET resources_allocated=false WHERE session_id='s-1'"), "forgetting allocation")
	expectReject(t, update("UPDATE studio.world_stage_sessions SET state='streaming' WHERE session_id='s-1'"), "streaming without bound lease")
	if err := update("UPDATE studio.world_stage_sessions SET lease_id='lease-1',fencing_token=7,lease_version=1,gpu_uuids=ARRAY['GPU-1'],lease_granted_at=now(),bound_at=now(),pod_uid='p',container_id='c',boot_id='b',state='streaming' WHERE session_id='s-1'"); err != nil {
		t.Fatal("acquiring -> streaming rejected:", err)
	}
	expectReject(t, update("UPDATE studio.world_stage_sessions SET lease_id='lease-2' WHERE session_id='s-1'"), "lease identity rewrite")
	expectReject(t, update("UPDATE studio.world_stage_sessions SET pod_uid='other' WHERE session_id='s-1'"), "bind target rewrite")
	expectReject(t, update("UPDATE studio.world_stage_sessions SET command_seq=0,generation=0 WHERE session_id='s-1'"), "counter rewind")
	expectReject(t, update("UPDATE studio.world_stage_sessions SET state='failed' WHERE session_id='s-1'"), "streaming -> failed skipping sealing")
	if err := update("UPDATE studio.world_stage_sessions SET state='sealing',sealing_reason='user_close',sealing_started_at=now() WHERE session_id='s-1'"); err != nil {
		t.Fatal("streaming -> sealing rejected:", err)
	}
	expectReject(t, update("UPDATE studio.world_stage_sessions SET state='closed' WHERE session_id='s-1'"), "closing allocated session without cleanup receipt")
	if err := update(`UPDATE studio.world_stage_sessions SET state='closed',cleanup_receipt='{"lease_state":"released"}' WHERE session_id='s-1'`); err != nil {
		t.Fatal("sealing -> closed rejected:", err)
	}
	expectReject(t, update("UPDATE studio.world_stage_sessions SET state='sealing' WHERE session_id='s-1'"), "terminal revival")
	expectReject(t, update("UPDATE studio.world_stage_sessions SET last_activity_at=now() WHERE session_id='s-1'"), "terminal mutation")

	insertStageSession(t, db, "org-a", "proj-a", "s-2", "k-2")
	expectReject(t, update("UPDATE studio.world_stage_sessions SET state='failed' WHERE session_id='s-2'"), "failed without never-allocated marker")
	if err := update("UPDATE studio.world_stage_sessions SET state='failed',never_allocated=true,failure_reason='INVALID' WHERE session_id='s-2'"); err != nil {
		t.Fatal("never allocated queued -> failed rejected:", err)
	}
	expectReject(t, update("DELETE FROM studio.world_stage_runtime_slots"), "slot delete while referenced")
}

func TestStageOneActiveSessionPerRuntimeSlot(t *testing.T) {
	ctx := context.Background()
	db := stageDB(t)
	insertStageSession(t, db, "org-a", "proj-a", "s-1", "k-1")
	_, err := db.Exec(ctx, `INSERT INTO studio.world_stage_sessions(organization_id,project_id,session_id,set_revision_id,idempotency_key,input_digest,requested_by,runtime_slot,run_nonce)
VALUES('org-b','proj-b','s-9','rev','k-9',$1,'u','world-stage-ue5',$2)`, strings.Repeat("b", 64), strings.Repeat("m", 32))
	expectReject(t, err, "second active session on the single-replica runtime")
	_, err = db.Exec(ctx, `INSERT INTO studio.world_stage_sessions(organization_id,project_id,session_id,set_revision_id,idempotency_key,input_digest,requested_by,runtime_slot,run_nonce)
VALUES('org-a','proj-a','s-10','rev','k-1',$1,'u','world-stage-ue5',$2)`, strings.Repeat("c", 64), strings.Repeat("o", 32))
	expectReject(t, err, "duplicate idempotency key within project")
}

func TestStageConcurrentSameKeyInsertsYieldOneSession(t *testing.T) {
	ctx := context.Background()
	db := stageDB(t)
	if _, err := db.Exec(ctx, "INSERT INTO studio.world_stage_runtime_slots(slot_id) VALUES('world-stage-ue5')"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tx, err := db.Begin(ctx)
			if err != nil {
				return
			}
			defer tx.Rollback(context.Background())
			if _, err = tx.Exec(ctx, "SELECT 1 FROM studio.world_stage_runtime_slots WHERE slot_id='world-stage-ue5' FOR UPDATE"); err != nil {
				return
			}
			var exists bool
			if err = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM studio.world_stage_sessions WHERE organization_id='org-a' AND project_id='proj-a' AND idempotency_key='same')").Scan(&exists); err != nil || exists {
				return
			}
			if _, err = tx.Exec(ctx, `INSERT INTO studio.world_stage_sessions(organization_id,project_id,session_id,set_revision_id,idempotency_key,input_digest,requested_by,runtime_slot,run_nonce)
VALUES('org-a','proj-a',$1,'rev','same',$2,'u','world-stage-ue5',$3)`, uuid.NewString(), strings.Repeat("d", 64), strings.Repeat("q", 32)); err != nil {
				return
			}
			if tx.Commit(ctx) == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	var n int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM studio.world_stage_sessions").Scan(&n); err != nil || n != 1 || ok != 1 {
		t.Fatal("concurrent open produced", n, "sessions;", ok, "commits", err)
	}
}

func TestStageTakeTenantKeyAndSealedImmutability(t *testing.T) {
	ctx := context.Background()
	db := stageDB(t)
	insertStageSession(t, db, "org-a", "proj-a", "s-1", "k-1")
	insertTake := func(org, project, take, write string) error {
		_, err := db.Exec(ctx, `INSERT INTO studio.world_stage_takes(organization_id,project_id,session_id,take_id,idempotency_key,request_digest,name,start_frame,end_frame,look_reproducibility,write_id,payload,sha256,size_bytes)
VALUES($1,$2,'s-1',$3,$3,$4,'Take',0,47,'l2_raw_cycles',$5,'{"schema_version":"take-log/v1"}',$6,42)`, org, project, take, strings.Repeat("e", 64), write, strings.Repeat("f", 64))
		return err
	}
	expectReject(t, insertTake("org-b", "proj-a", "t-x", uuid.NewString()), "cross-tenant take")
	expectReject(t, insertTake("org-a", "proj-b", "t-y", uuid.NewString()), "cross-project take")
	if err := insertTake("org-a", "proj-a", "t-1", uuid.NewString()); err != nil {
		t.Fatal("valid take rejected:", err)
	}
	expectReject(t, func() error {
		_, err := db.Exec(ctx, "UPDATE studio.world_stage_takes SET state='sealed' WHERE take_id='t-1'")
		return err
	}(), "seal without artifact")
	expectReject(t, func() error {
		_, err := db.Exec(ctx, "UPDATE studio.world_stage_takes SET sha256=$1 WHERE take_id='t-1'", strings.Repeat("0", 64))
		return err
	}(), "hash rewrite while sealing")
	if _, err := db.Exec(ctx, "UPDATE studio.world_stage_takes SET state='sealed',artifact_store_id='s',artifact_id='a',artifact_version_id='v',sealed_at=now() WHERE take_id='t-1'"); err != nil {
		t.Fatal("seal rejected:", err)
	}
	for label, sql := range map[string]string{
		"sealed artifact rewrite": "UPDATE studio.world_stage_takes SET artifact_id='other' WHERE take_id='t-1'",
		"sealed payload rewrite":  `UPDATE studio.world_stage_takes SET payload='{}' WHERE take_id='t-1'`,
		"sealed delete":           "DELETE FROM studio.world_stage_takes WHERE take_id='t-1'",
		"truncate takes":          "TRUNCATE studio.world_stage_takes",
	} {
		_, err := db.Exec(ctx, sql)
		expectReject(t, err, label)
	}
}

func TestStageWriterGateRejectsAllWritesWhenClosed(t *testing.T) {
	ctx := context.Background()
	db := stageDB(t)
	insertStageSession(t, db, "org-a", "proj-a", "s-1", "k-1")
	if _, err := db.Exec(ctx, "UPDATE studio.world_handoff SET state='closed'"); err != nil {
		t.Fatal(err)
	}
	for label, sql := range map[string]string{
		"insert slot":    "INSERT INTO studio.world_stage_runtime_slots(slot_id) VALUES('other-slot')",
		"update session": "UPDATE studio.world_stage_sessions SET last_activity_at=now()",
		"delete session": "DELETE FROM studio.world_stage_sessions",
		"truncate cmds":  "TRUNCATE studio.world_stage_commands",
		"insert command": `INSERT INTO studio.world_stage_commands(organization_id,project_id,session_id,command_seq,generation,kind,request_digest,payload) VALUES('org-a','proj-a','s-1',1,1,'control_light','` + strings.Repeat("a", 64) + `','{}')`,
		"update takes":   "UPDATE studio.world_stage_takes SET name='x'",
	} {
		_, err := db.Exec(ctx, sql)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "55000" {
			t.Fatal("closed writer gate did not reject", label, err)
		}
	}
}

func TestStageCommandLogAppendOnly(t *testing.T) {
	ctx := context.Background()
	db := stageDB(t)
	insertStageSession(t, db, "org-a", "proj-a", "s-1", "k-1")
	ins := `INSERT INTO studio.world_stage_commands(organization_id,project_id,session_id,command_seq,generation,kind,idempotency_key,request_digest,payload) VALUES('org-a','proj-a','s-1',$1,1,'control_light',$2,$3,'{"light_id":"key"}')`
	if _, err := db.Exec(ctx, ins, 1, "c-1", strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	_, err := db.Exec(ctx, ins, 2, "c-1", strings.Repeat("b", 64))
	expectReject(t, err, "duplicate command idempotency key")
	_, err = db.Exec(ctx, `INSERT INTO studio.world_stage_commands(organization_id,project_id,session_id,command_seq,generation,kind,request_digest,payload) VALUES('org-b','proj-a','s-1',3,1,'control_light',$1,'{}')`, strings.Repeat("a", 64))
	expectReject(t, err, "cross-tenant command")
	if _, err = db.Exec(ctx, "UPDATE studio.world_stage_commands SET status='applied',applied_frame_id=120,applied_at=now() WHERE command_seq=1"); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(ctx, "UPDATE studio.world_stage_commands SET applied_frame_id=1 WHERE command_seq=1")
	expectReject(t, err, "applied command rewrite")
	_, err = db.Exec(ctx, "DELETE FROM studio.world_stage_commands")
	expectReject(t, err, "command delete")
}
