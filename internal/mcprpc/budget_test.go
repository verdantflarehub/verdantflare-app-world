package mcprpc

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
)

func TestBudgetDispatch(t *testing.T) {
	controls := map[string]any{"approval_id": nil}
	for name, args := range map[string]map[string]any{"world.list": controls, "world.budget": {"arguments": controls}} {
		w := httptest.NewRecorder()
		if !RejectBudgetFields(w, Request{ID: json.RawMessage("1")}, name, args) || w.Code != 400 {
			t.Fatal(name)
		}
		var reply struct {
			Result struct{ StructuredContent map[string]string }
		}
		data := w.Body.Bytes()
		if json.Unmarshal(data, &reply) != nil || reply.Result.StructuredContent["field"] != "approval_id" || reply.Result.StructuredContent["code"] != "unsupported_parameter" {
			t.Fatal(string(data))
		}
	}
	if RejectBudgetFields(httptest.NewRecorder(), Request{}, "world.register", map[string]any{"metadata": controls}) {
		t.Fatal("nested business data")
	}
}
