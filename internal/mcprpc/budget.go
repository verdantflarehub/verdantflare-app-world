package mcprpc

import (
	"encoding/json"
	"net/http"
)

func BudgetField(args map[string]any) string {
	for _, key := range []string{"budget_limit", "budget_unit", "budget_per_call", "price_ceiling", "total_budget", "points", "platform_points", "budget", "quote_id", "approval", "approved", "approval_id", "budget_approved"} {
		if _, ok := args[key]; ok {
			return key
		}
	}
	return ""
}

// RejectBudgetFields checks only tool controls, leaving embedded business data intact.
func RejectBudgetFields(w http.ResponseWriter, req Request, name string, args map[string]any) bool {
	key := BudgetField(args)
	if key == "" && name == "world.budget" {
		target, _ := args["arguments"].(map[string]any)
		key = BudgetField(target)
	}
	if key == "" {
		return false
	}
	data := map[string]string{"code": "unsupported_parameter", "field": key}
	body, _ := json.Marshal(data)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	Result(w, req, map[string]any{"isError": true, "structuredContent": data, "content": []map[string]string{{"type": "text", "text": string(body)}}})
	return true
}
