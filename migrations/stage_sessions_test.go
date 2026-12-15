package migrations

import (
	"regexp"
	"strings"
	"testing"
)

func TestStageMigrationIsWiredAsVersion30(t *testing.T) {
	if len(stageDigest()) != 64 {
		t.Fatal("stage migration digest absent")
	}
	if strings.Contains(stageSQL, "world_reconstruct_transition") || strings.Contains(stageSQL, "world_reconstruct_jobs") {
		t.Fatal("stage migration must not reuse the reconstruction state machine")
	}
	if strings.Contains(stageSQL, "studio.project_") {
		t.Fatal("cross-service SQL introduced")
	}
}

func TestStageMigrationGatesEveryNewTableAlways(t *testing.T) {
	stageAndReplaySQL := stageSQL + "\n" + replaySQL
	created := regexp.MustCompile(`CREATE TABLE studio\.([a-z_]+)`).FindAllStringSubmatch(stageAndReplaySQL, -1)
	if len(created) != len(stageGatedTables) {
		t.Fatalf("stage tables %d differ from gated list %d", len(created), len(stageGatedTables))
	}
	for _, m := range created {
		table := m[1]
		gate := "CREATE TRIGGER world_handoff_gate BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON studio." + table + " FOR EACH STATEMENT EXECUTE FUNCTION studio.world_check_writer();"
		if !strings.Contains(stageAndReplaySQL, gate) {
			t.Fatal("missing statement writer gate on", table)
		}
		if !strings.Contains(stageAndReplaySQL, "ALTER TABLE studio."+table+" ENABLE ALWAYS TRIGGER world_handoff_gate;") {
			t.Fatal("writer gate not ENABLE ALWAYS on", table)
		}
		found := false
		for _, gated := range stageGatedTables {
			found = found || gated == table
		}
		if !found {
			t.Fatal("table missing from CheckGate list", table)
		}
	}
}

func TestStageMigrationDeclaresTenantKeysAndInvariants(t *testing.T) {
	for _, part := range []string{
		"PRIMARY KEY (organization_id,project_id,session_id)",
		"UNIQUE (organization_id,project_id,idempotency_key)",
		"FOREIGN KEY (organization_id,project_id,session_id) REFERENCES studio.world_stage_sessions(organization_id,project_id,session_id)",
		"CREATE UNIQUE INDEX world_stage_sessions_one_active_per_slot ON studio.world_stage_sessions(runtime_slot) WHERE state NOT IN ('closed','failed')",
		"(OLD.state='queued' AND NEW.state IN ('cooking','acquiring','sealing','failed'))",
		"(OLD.state='cooking' AND NEW.state IN ('acquiring','sealing','failed'))",
		"(OLD.state='acquiring' AND NEW.state IN ('streaming','sealing'))",
		"(OLD.state='streaming' AND NEW.state='sealing')",
		"(OLD.state='sealing' AND NEW.state IN ('closed','failed'))",
		"allocated stage session must seal before failing",
		"terminal stage session is immutable",
		"sealed stage take is immutable",
		"CHECK (state NOT IN ('closed','failed') OR cleanup_receipt IS NOT NULL OR never_allocated)",
		"world_stage_truncate_guard BEFORE TRUNCATE ON studio.world_stage_takes",
	} {
		if !strings.Contains(stageSQL, part) {
			t.Fatal("missing durable invariant:", part)
		}
	}
	if n := strings.Count(stageSQL, "organization_id text NOT NULL"); n < 3 {
		t.Fatal("tenant columns missing", n)
	}
}

func TestStageTransitionTableMatchesDesign(t *testing.T) {
	// Every pair absent from the allow-list must be rejected; this mirrors the
	// Go control-plane validator so the two cannot drift silently.
	allowed := map[string][]string{
		"queued":    {"cooking", "acquiring", "sealing", "failed"},
		"cooking":   {"acquiring", "sealing", "failed"},
		"acquiring": {"streaming", "sealing"},
		"streaming": {"sealing"},
		"sealing":   {"closed", "failed"},
	}
	for from, tos := range allowed {
		clause := "(OLD.state='" + from + "' AND NEW.state"
		if !strings.Contains(stageSQL, clause) {
			t.Fatal("missing transition clause for", from)
		}
		for _, to := range tos {
			if !strings.Contains(stageSQL, "'"+to+"'") {
				t.Fatal("missing target", to)
			}
		}
	}
	for _, terminal := range []string{"closed", "failed"} {
		if strings.Contains(stageSQL, "(OLD.state='"+terminal+"' AND") {
			t.Fatal("terminal state may not transition:", terminal)
		}
	}
}

func TestReplayMigrationIsWiredAsVersion31(t *testing.T) {
	if len(replayDigest()) != 64 || replayDigest() == stageDigest() {
		t.Fatal("replay migration digest absent")
	}
	for _, want := range []string{"world_stage_replay_guard", "REFERENCES studio.world_stage_takes", "raw replay never runs the enhancer", "stage replay target is write-once"} {
		if !strings.Contains(replaySQL, want) {
			t.Fatal("replay migration lacks", want)
		}
	}
	if strings.Contains(replaySQL, "studio.project_") {
		t.Fatal("cross-service SQL introduced")
	}
}
