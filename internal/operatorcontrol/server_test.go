package operatorcontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWorldOperatorsMCPACLAndStopGate(t *testing.T) {
	for _, spec := range []OperatorSpec{WorldMirrorSpec(), World3DGSSpec(), WorldDLSS5Spec()} {
		t.Run(spec.AppID, func(t *testing.T) {
			stopped := false
			srv := NewServer(spec)
			srv.IsStopped = func(context.Context) bool { return stopped }

			wDash := httptest.NewRecorder()
			srv.ServeHTTP(wDash, httptest.NewRequest(http.MethodGet, "/", nil))
			dash := wDash.Body.String()
			for _, must := range []string{"任务列表", "引擎监控", "三维重建对比视口", "<th>名称</th><th>状态</th><th>资源</th><th>运行时长</th>", "↻"} {
				if !strings.Contains(dash, must) {
					t.Fatalf("dashboard missing %q", must)
				}
			}

			wList := httptest.NewRecorder()
			srv.ServeHTTP(wList, httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":"1","method":"tools/list"}`)))
			if wList.Code != http.StatusOK || !strings.Contains(wList.Body.String(), spec.Tool.Name) {
				t.Fatalf("tools/list failed: %d %s", wList.Code, wList.Body.String())
			}

			callBody, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0", "id": "2", "method": "tools/call",
				"params": map[string]any{
					"name": spec.Tool.Name,
					"arguments": map[string]any{
						"project_id":        "prj-w1",
						"prior_revision_id": "rev-w1",
						"input_file_ids":    []string{"file-1"},
						"idempotency_key":   "idem-w1",
					},
				},
			})
			req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(callBody))
			req.Header.Set("X-User-Id", "u1")
			req.Header.Set("X-Organization-Id", "org-1")
			wCall := httptest.NewRecorder()
			srv.ServeHTTP(wCall, req)
			if wCall.Code != http.StatusOK || !strings.Contains(wCall.Body.String(), `"job_id"`) {
				t.Fatalf("tools/call failed: %d %s", wCall.Code, wCall.Body.String())
			}

			// Cross-org isolation
			reqOrg2 := httptest.NewRequest(http.MethodGet, "/api/v1/tasks", nil)
			reqOrg2.Header.Set("X-User-Id", "u2")
			reqOrg2.Header.Set("X-Organization-Id", "org-2")
			wOrg2 := httptest.NewRecorder()
			srv.ServeHTTP(wOrg2, reqOrg2)
			if !strings.Contains(wOrg2.Body.String(), `"items":[]`) {
				t.Fatalf("org-2 saw org-1 tasks: %s", wOrg2.Body.String())
			}

			// APP_STOPPED gate
			stopped = true
			reqStop := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(callBody))
			reqStop.Header.Set("X-User-Id", "u1")
			reqStop.Header.Set("X-Organization-Id", "org-1")
			wStop := httptest.NewRecorder()
			srv.ServeHTTP(wStop, reqStop)
			if wStop.Code != http.StatusConflict || !strings.Contains(wStop.Body.String(), "APP_STOPPED") {
				t.Fatalf("expected 409 APP_STOPPED, got %d %s", wStop.Code, wStop.Body.String())
			}
		})
	}
}
