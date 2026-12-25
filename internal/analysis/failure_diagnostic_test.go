package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestFailureDiagnosticAudioConflict(t *testing.T) {
	report := []byte(`{"issues":[{"code":"audio_layer_conflict","path":"intervals[10]"}]}`)
	d := projectFailure("audio-60000-120000", 0, "observation_invalid", report, "", "", "unknown")
	if d.StepKey != "audio-60000-120000" || d.ErrorCode != "observation_invalid" || len(d.Issues) != 1 || d.Issues[0] != (Issue{"audio_layer_conflict", "intervals[10]"}) || d.SettlementStatus != "unknown" {
		t.Fatalf("%+v", d)
	}
}
func TestFailureDiagnosticAssociation(t *testing.T) {
	d := projectFailure(AssociationStepKey, 1, "association_invalid", nil, "", "", "unknown")
	if d.StepKey != AssociationStepKey || d.Attempt != 1 || d.ErrorCode != "association_invalid" || len(d.Issues) != 0 || d.NativeErrorCode != "unknown" {
		t.Fatalf("%+v", d)
	}
}
func TestFailureDiagnosticRedaction(t *testing.T) {
	secret := "private_account_secret"
	report := []byte(`{"message":"private_account_secret","issues":[{"code":"private_account_secret","path":"input.private_account_secret"},{"code":"audio_layer_conflict","path":"https://private_account_secret"}]}`)
	d := projectFailure(secret, 0, secret, report, secret, secret, secret)
	raw, _ := json.Marshal(d)
	if strings.Contains(string(raw), secret) || strings.Contains(string(raw), "https") || d.StepKey != "unknown" || d.Issues[0].Path != "output" {
		t.Fatal(string(raw))
	}
}
func TestFailureDiagnosticSettlement(t *testing.T) {
	for _, tc := range []struct{ amount, source, want string }{{"0", "provider_reported", "known"}, {"0.12", "price_table", "known"}, {"0.50", "unknown", "unknown"}, {"", "provider_reported", "unknown"}, {"-1", "provider_reported", "unknown"}, {"NaN", "price_table", "unknown"}, {"0.50", "reservation", "unknown"}} {
		t.Run(tc.amount+tc.source, func(t *testing.T) {
			d := projectFailure(AssociationStepKey, 0, "association_invalid", nil, "", tc.amount, tc.source)
			if d.SettlementStatus != tc.want {
				t.Fatalf("%+v", d)
			}
		})
	}
}
func TestFailureDiagnosticHistoryQueryIsolation(t *testing.T) {
	query := failureDiagnosticSQL()
	if strings.Contains(query, "current_") || strings.Contains(query, "UPDATE") {
		t.Fatal("history must be immutable base rows")
	}
	parts := strings.Split(query, " UNION ALL ")
	if len(parts) != 8 {
		t.Fatal(len(parts))
	}
	for _, p := range parts {
		if !strings.Contains(p, "WHERE organization_id=$1 AND owner_id=$2 AND task_id=$3 AND state='failed'") {
			t.Fatal("unscoped history query")
		}
	}
}
func TestRetryLoadsOnlyMatchingNativeFailure(t *testing.T) {
	call := completeCall()
	call.State = "failed"
	summary := terminalCallReceipt(call)
	needs := func(raw json.RawMessage) bool { return needsNativeResult(raw, call.TaskID, call.ModelID, call.CallID) }
	if !needs(summary) || !needs(nil) {
		t.Fatal("cannot recover failed call")
	}
	if needsNativeResult(summary, call.TaskID, "other", call.CallID) || needsNativeResult(summary, "other", call.ModelID, call.CallID) {
		t.Fatal("wrong binding accepted")
	}
	var full map[string]any
	if err := json.Unmarshal(summary, &full); err != nil {
		t.Fatal(err)
	}
	full["analysis"] = map[string]any{}
	raw, _ := json.Marshal(full)
	if needs(raw) {
		t.Fatal("native document replaced")
	}
	call.State = "acceptance_unknown"
	if needs(terminalCallReceipt(call)) {
		t.Fatal("unknown call treated as failure")
	}
}

func TestTerminalCallDiagnosticReceipt(t *testing.T) {
	var call Call
	if err := json.Unmarshal([]byte(`{"reason_code":"output_schema_mismatch","account_id":"secret","error":{"message":"secret"},"settlement":{"amount":null,"source":"unknown"}}`), &call); err != nil {
		t.Fatal(err)
	}
	raw := terminalCallReceipt(call)
	if strings.Contains(string(raw), "secret") || !strings.Contains(string(raw), "output_schema_mismatch") {
		t.Fatal(string(raw))
	}
	call.ReasonCode = "private_account_secret"
	if strings.Contains(string(terminalCallReceipt(call)), "private_account_secret") {
		t.Fatal("unsafe code persisted")
	}
}

type diagnosticIdentityFixture struct {
	task Task
	err  error
}

func (f diagnosticIdentityFixture) Task(context.Context, string, string, string) (Task, error) {
	return f.task, f.err
}

func TestFailureDiagnosticOwnerIsolation(t *testing.T) {
	identity := Task{OrganizationID: "organization", OwnerID: "owner", TaskID: "task"}
	for _, tc := range []struct{ name, org, owner, task string }{{"organization", "other", "owner", "task"}, {"owner", "organization", "other", "task"}, {"task", "organization", "owner", "other"}} {
		t.Run(tc.name, func(t *testing.T) {
			// A nil query backend proves mismatched identities cannot read any history,
			// even if a faulty task adapter returns a record from another scope.
			_, err := readFailureDiagnostics(context.Background(), diagnosticIdentityFixture{task: identity}, nil, tc.org, tc.owner, tc.task)
			if !errors.Is(err, ErrMissing) {
				t.Fatal(err)
			}
		})
	}
	_, err := readFailureDiagnostics(context.Background(), diagnosticIdentityFixture{err: ErrMissing}, nil, "organization", "owner", "task")
	if !errors.Is(err, ErrMissing) {
		t.Fatal(err)
	}
}
