package operatorcontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOperatorBudget(t *testing.T) {
	for _, spec := range []OperatorSpec{WorldMirrorSpec(), World3DGSSpec(), WorldDLSS5Spec(), WorldCaptureSpec()} {
		t.Run(spec.AppID, func(t *testing.T) {
			s := NewServer(spec)
			s.IsStopped = func(context.Context) bool { t.Fatal("unexpected execution gate"); return true }
			name := strings.Split(spec.Tool.Name, ".")[0] + ".budget"
			call := func(method, tool, project string, args map[string]any, want int, fragment string) {
				body, _ := json.Marshal(map[string]any{"id": 1, "jsonrpc": "2.0", "method": method, "params": map[string]any{"name": tool, "arguments": args}})
				r := httptest.NewRequest("POST", "/mcp", bytes.NewReader(body))
				r.Header.Set("X-User-Id", "u")
				r.Header.Set("X-Organization-Id", "org")
				r.Header.Set("X-Project-Id", project)
				w := httptest.NewRecorder()
				s.ServeHTTP(w, r)
				if w.Code != want || !strings.Contains(w.Body.String(), fragment) || strings.Contains(w.Body.String(), "private") {
					t.Fatalf("%d %s", w.Code, w.Body.String())
				}
				if method == "tools/call" && want == 200 {
					var rpc struct {
						Result struct {
							Basis          map[string]any
							Status, Reason string
							Points         json.RawMessage
							Items          []struct {
								Source, Unit string
								Amount       json.RawMessage
							}
						}
					}
					if err := json.Unmarshal(w.Body.Bytes(), &rpc); err != nil {
						t.Fatal(err)
					}
					q := rpc.Result
					if q.Status != "unknown" || string(q.Points) != "null" || len(q.Items) != 1 || q.Items[0].Source != strings.TrimSuffix(name, ".budget") || q.Items[0].Unit != "gpu_minutes" || string(q.Items[0].Amount) != "null" {
						t.Fatal(w.Body.String())
					}
					frames, has := q.Basis["frame_count"]
					if has != (spec.AppID == "world-dlss5") || frames != nil || (has && !strings.Contains(q.Reason, "Frame count")) {
						t.Fatal(w.Body.String())
					}
				}
			}
			prefix := strings.ReplaceAll(spec.AppID, "-", "")
			if name != prefix+".budget" {
				t.Fatal(name)
			}
			call("tools/list", "", "p", nil, 200, name)
			args := map[string]any{"project_id": "p"}
			for _, k := range spec.Tool.RequiredFields {
				switch k {
				case "project_id":
				case "input_file_ids":
					args[k] = []string{"private", "second"}
				default:
					args[k] = "private"
				}
			}
			env := map[string]any{"tool": spec.Tool.Name, "arguments": args}
			call("tools/call", name, "p", env, 200, `"input_count":2`)
			call("tools/call", name, "other", env, 403, "PERMISSION_DENIED")
			for _, ids := range [][]string{nil, {}, {" "}} {
				args["input_file_ids"] = ids
				call("tools/call", name, "p", env, 400, "invalid_argument")
			}
			args["input_file_ids"] = []string{"private"}
			call("tools/call", name, "p", env, 200, "\"input_count\":1")
			if spec.AppID == "world-dlss5" {
				call("tools/call", name, "p", env, 200, "\"frame_count\":null")
				args["frame_count"] = 123
				call("tools/call", name, "p", env, 400, "invalid_argument")
				delete(args, "frame_count")
			}
			for _, key := range []string{"budget_limit", "budget_unit", "budget_per_call", "price_ceiling", "total_budget", "points", "platform_points", "budget", "quote_id", "approval", "approved", "approval_id", "budget_approved"} {
				args[key] = nil
				call("tools/call", name, "p", env, 400, "unsupported_parameter")
				call("tools/call", spec.Tool.Name, "p", args, 400, "unsupported_parameter")
				delete(args, key)
				for _, prefix := range []string{"", "params."} {
					data := map[string]any{key: nil}
					if prefix != "" {
						data = map[string]any{"params": data}
					}
					body, _ := json.Marshal(data)
					r := httptest.NewRequest("POST", "/api/v1/tasks", bytes.NewReader(body))
					r.Header.Set("X-User-Id", "u")
					r.Header.Set("X-Organization-Id", "org")
					r.Header.Set("X-Project-Id", "p")
					w := httptest.NewRecorder()
					NewServer(spec).ServeHTTP(w, r)
					var response struct{ Code, Field string }
					if w.Code != 400 || json.Unmarshal(w.Body.Bytes(), &response) != nil || response.Code != "unsupported_parameter" || response.Field != prefix+key {
						t.Fatalf("%s %s%s: %d %s", spec.AppID, prefix, key, w.Code, w.Body.String())
					}
				}
			}
			for _, bad := range []string{name, "external.generate"} {
				env["tool"] = bad
				call("tools/call", name, "p", env, 404, "tool_not_found")
			}
			if len(s.tasks) != 0 {
				t.Fatal("submitted")
			}
		})
	}
}
