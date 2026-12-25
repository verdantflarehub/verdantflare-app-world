package analysis

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
)

// FailureDiagnostic deliberately has no free-text message or native document.
type FailureDiagnostic struct {
	StepKey          string  `json:"step_key"`
	Attempt          int     `json:"attempt"`
	ErrorCode        string  `json:"error_code"`
	NativeErrorCode  string  `json:"native_error_code"`
	Issues           []Issue `json:"issues"`
	SettlementStatus string  `json:"settlement_status"`
}

var diagnosticStep = regexp.MustCompile(`^(?:visual-[0-9]+-[0-9]+|audio-[0-9]+-[0-9]+|association-v1|prompts-v1-[0-9]{4,8}|results-v1-(?:character|scene|prop|shot|script|style|music|method)-[0-9]{4,8})$`)
var diagnosticPath = regexp.MustCompile(`^(?:step|input|mime|receipt|output|native_result|video_range|response_schema_sha256|entities|key|name|description|shots|entity_keys|composition|camera_motion|subject_motion|graphic_motion|lighting|beats|visible_text|text|findings|shot_keys|narrative|character|scene|prop|cinematography|editing|graphics|style|speakers|speech|speaker_key|language|music|rhythm|instruments|vocal|sound_effects|intervals)(?:\[[0-9]{1,8}\])?(?:\.(?:input|mime|video_range|response_schema_sha256|output|key|name|description|entity_keys|composition|camera_motion|subject_motion|graphic_motion|lighting|beats|visible_text|text|shot_keys|narrative|character|scene|prop|cinematography|editing|graphics|style|speaker_key|language|rhythm|instruments|vocal)(?:\[[0-9]{1,8}\])?)*$`)
var settlementAmount = regexp.MustCompile(`^(?:0|[1-9][0-9]{0,11})(?:\.[0-9]{1,8})?$`)

func allowedDiagnosticCode(code string) string {
	switch code {
	case "native_rejected", "native_failed", "native_binding_mismatch", "observation_invalid", "association_invalid", "prompt_invalid", "result_invalid",
		"invalid_native_result", "native_document_mismatch", "invalid_step", "source_mismatch", "wrong_modality", "native_call_unverified", "native_input_mismatch", "native_range_mismatch", "native_schema_mismatch", "native_output_mismatch", "invalid_json", "invalid_schema", "invalid_time", "empty_observation", "range_outside_source", "timeline_gap", "timeline_overlap", "timeline_incomplete", "duplicate_or_empty_key", "unresolved_reference", "output_scope_mismatch", "invalid_continuation", "text_outside_shot", "missing_dimension", "audio_layer_conflict", "missing_speech", "missing_music", "missing_sound_effect", "missing_mixed_layers",
		"output_schema_mismatch", "output_incomplete", "upload_start_unavailable", "upload_chunk_unavailable", "invalid_provider_url", "invalid_upload_granularity", "invalid_provider_file", "file_processing_unavailable", "provider_file_changed", "file_not_ready", "provider_file_mismatch", "invalid_provider_file_uri", "source_read_timeout", "source_write_timeout", "source_connect_timeout", "source_proxy_unavailable", "source_preparation_failed":
		return code
	default:
		return "unknown"
	}
}

func projectFailure(key string, attempt int, code string, report []byte, nativeCode, amount, source string) FailureDiagnostic {
	if !diagnosticStep.MatchString(key) {
		key = "unknown"
	}
	d := FailureDiagnostic{StepKey: key, Attempt: attempt, ErrorCode: allowedDiagnosticCode(code), NativeErrorCode: allowedDiagnosticCode(nativeCode), Issues: []Issue{}, SettlementStatus: "unknown"}
	var r Report
	if json.Unmarshal(report, &r) == nil {
		for _, issue := range r.Issues {
			issue.Code = allowedDiagnosticCode(issue.Code)
			if len(issue.Path) > 256 || !diagnosticPath.MatchString(issue.Path) {
				issue.Path = "output"
			}
			d.Issues = append(d.Issues, issue)
		}
	}
	// A reservation is never a settlement. Unknown/missing sources fail closed.
	if settlementAmount.MatchString(amount) && (source == "provider_reported" || source == "price_table") {
		d.SettlementStatus = "known"
	}
	return d
}

// Select only safe diagnostic candidates; never load requests or raw media.
// Every UNION arm is independently tenant/owner/task scoped. Base tables retain
// failures superseded by retries and deterministic revalidation overlays.
func failureDiagnosticSQL() string {
	var parts []string
	for _, table := range []string{"steps", "step_retries", "associations", "association_retries", "prompt_batches", "prompt_retries", "result_batches", "result_retries"} {
		key, report, attempt := "batch_key", "NULL::jsonb", "0"
		if strings.HasPrefix(table, "step") {
			key, report = "step_key", "report"
		}
		if strings.HasPrefix(table, "association") {
			key = "'association-v1'::text"
		}
		if strings.HasSuffix(table, "retries") {
			attempt = "attempt"
		}
		parts = append(parts, `SELECT `+key+` AS step_key,`+attempt+` AS attempt,COALESCE(error_code,''),`+report+`,COALESCE(native_result->>'reason_code',''),COALESCE(native_result->'settlement'->>'amount',''),COALESCE(native_result->'settlement'->>'source','') FROM studio.world_analysis_`+table+` WHERE organization_id=$1 AND owner_id=$2 AND task_id=$3 AND state='failed'`)
	}
	return strings.Join(parts, " UNION ALL ") + " ORDER BY step_key,attempt"
}

func (s PGStore) FailureDiagnostics(ctx context.Context, org, owner, task string) ([]FailureDiagnostic, error) {
	return readFailureDiagnostics(ctx, s, s.DB, org, owner, task)
}

type diagnosticTaskReader interface {
	Task(context.Context, string, string, string) (Task, error)
}
type diagnosticQuery interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func readFailureDiagnostics(ctx context.Context, tasks diagnosticTaskReader, db diagnosticQuery, org, owner, task string) ([]FailureDiagnostic, error) {
	// Task performs UUID validation and an exact owner/organization lookup.
	identity, err := tasks.Task(ctx, org, owner, task)
	if err != nil {
		return nil, err
	}
	if identity.OrganizationID != org || identity.OwnerID != owner || identity.TaskID != task {
		return nil, ErrMissing
	}
	rows, err := db.Query(ctx, failureDiagnosticSQL(), org, owner, task)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []FailureDiagnostic{}
	for rows.Next() {
		var key, code, nativeCode, amount, source string
		var attempt int
		var report []byte
		if err = rows.Scan(&key, &attempt, &code, &report, &nativeCode, &amount, &source); err != nil {
			return nil, err
		}
		out = append(out, projectFailure(key, attempt, code, report, nativeCode, amount, source))
	}
	return out, rows.Err()
}

// Persist a typed receipt on terminal channel failure; never copy account/error
// messages from the channel response. Existing immutable failures stay untouched.
// A diagnostic receipt records the outcome, not the native analysis document.
// Only a matching failed call may be looked up. The retry verifier still
// authenticates the full result against the original frozen request.
func needsNativeResult(data json.RawMessage, task, model, id string) bool {
	if !validUUID(id) {
		return false
	}
	if len(data) == 0 {
		return true
	}
	var receipt struct {
		Call
		Analysis json.RawMessage `json:"analysis"`
	}
	return json.Unmarshal(data, &receipt) == nil && len(receipt.Analysis) == 0 &&
		receipt.State == "failed" && receipt.matches(task, model, id)
}

func terminalCallReceipt(call Call) json.RawMessage {
	call.ReasonCode = allowedDiagnosticCode(call.ReasonCode)
	if call.Settlement.Amount == nil || !settlementAmount.MatchString(*call.Settlement.Amount) || (call.Settlement.Source != "provider_reported" && call.Settlement.Source != "price_table") {
		call.Settlement.Amount = nil
		call.Settlement.Source = "unknown"
	}
	raw, _ := json.Marshal(call)
	return raw
}
