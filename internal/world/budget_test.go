package world

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBudgetTargets(t *testing.T) {
	schemas, err := budgetSchemas()
	if err != nil || len(schemas) != 28 {
		t.Fatal(len(schemas), err)
	}
	for _, name := range []string{"world.budget", "image.generate", ""} {
		if _, err := estimateWorld(budgetRequest{name, map[string]any{}}); err == nil {
			t.Fatal(name)
		}
	}
	raw, _ := json.Marshal(analyzeFixture())
	var args map[string]any
	json.Unmarshal(raw, &args)
	delete(args, "task_id")
	q, err := estimateWorld(budgetRequest{"world.analyze", args})
	data, _ := json.Marshal(q)
	if err != nil || q.Status != "unknown" || q.Points != nil || q.Items[0].Amount != nil || strings.Contains(string(data), "guidance") || strings.Contains(string(data), "draft_id") {
		t.Fatal(string(data), err)
	}
	if _, err := DecodeAnalyzeRequest(mustQuoteJSON(args)); err == nil {
		t.Fatal("execution key removed")
	}
	for _, key := range []string{"budget_limit", "budget_unit", "budget_per_call", "price_ceiling", "total_budget", "points", "platform_points", "budget", "quote_id", "approval", "approved", "approval_id", "budget_approved"} {
		args[key] = nil
		if _, err := estimateWorld(budgetRequest{"world.analyze", args}); err != budgetParameterError(key) {
			t.Fatal(key, err)
		}
		delete(args, key)
	}
	for _, x := range []budgetRequest{{"world.commit_status", map[string]any{}}, {"world.analyze", map[string]any{"mode": "get"}}, {"world.draft", map[string]any{"mode": "status"}}, {"world.list", map[string]any{"limit": -1}}} {
		if _, err := estimateWorld(x); err == nil {
			t.Fatal(x)
		}
	}
}
func mustQuoteJSON(args map[string]any) []byte { b, _ := json.Marshal(args); return b }
func TestBudgetStage(t *testing.T) {
	a := map[string]any{"session_id": newID(), "start_frame": 3, "end_frame": 8}
	q, err := estimateWorld(budgetRequest{"world.stage.record_take", a})
	if err != nil || q.Basis["frame_count"] != uint64(6) || q.Status != "unknown" {
		t.Fatal(q, err)
	}
	a["end_frame"] = 1
	if _, err := estimateWorld(budgetRequest{"world.stage.record_take", a}); err == nil {
		t.Fatal("reversed frames")
	}
}

func TestBudgetMCPReadOnly(t *testing.T) {
	token := strings.Repeat("x", 32)
	svc := &Service{}
	h, err := svc.MCPHandler(token)
	if err != nil {
		t.Fatal(err)
	}
	call := func(args string, bearer string, status int, want string) {
		t.Helper()
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"world.budget","arguments":` + args + `}}`
		req := httptest.NewRequest("POST", "/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+bearer)
		for _, key := range []string{"X-User-Id", "X-Organization-Id", "X-Request-Id"} {
			req.Header.Set(key, newID())
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != status || !strings.Contains(rec.Body.String(), want) {
			t.Fatal(rec.Code, rec.Body.String())
		}
		if status == 200 {
			var output struct {
				Result struct{ StructuredContent map[string]any }
			}
			if json.Unmarshal(rec.Body.Bytes(), &output) != nil || len(output.Result.StructuredContent) != 7 || output.Result.StructuredContent["points"] != nil {
				t.Fatal(rec.Body.String())
			}
		}
	}
	const list = `{"tool":"world.list","arguments":{"limit":2}}`
	call(list, "wrong", 403, "Forbidden")
	call(list, token, 200, "free")
	call(`{"tool":"world.analyze","arguments":{"mode":"submit"}}`, token, 400, "arguments.source")
	call(`{"tool":"world.draft","arguments":{"mode":"status"}}`, token, 400, "arguments.commit_id")
	call(`{"tool":"world.budget","arguments":{}}`, token, 404, "tool_not_found")
	call(`{"tool":"world.list","arguments":{"budget_limit":null}}`, token, 400, "unsupported_parameter")
	call(`{"tool":"world.job_status","arguments":{}}`, token, 400, "arguments.job_id")
	call(`{"tool":"world.analyze","arguments":{"mode":"capabilities"}}`, token, 200, "free")
}

func TestDashboardTakeQuote(t *testing.T) {
	args := map[string]any{"session_id": "stage-1", "frame_count": 48}
	req := budgetRequest{"world.stage.record_take", args}
	q, err := estimateWorld(req)
	if err != nil || q.Basis["frame_count"] != 48 {
		t.Fatal(q, err)
	}
	args["start_frame"] = 0
	if _, err := estimateWorld(req); err == nil {
		t.Fatal("mixed frame windows")
	}
}
