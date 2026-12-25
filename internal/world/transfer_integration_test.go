//go:build integration

package world

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/verdantflarehub/verdantflare-app-world/internal/strictjson"
)

func checkTransfer(t *testing.T, s *Service, p Principal, input transferRequest, want int) string {
	t.Helper()
	token := strings.Repeat("w", 32)
	h, err := s.HTTPHandler(token)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/internal/v1/world/authorize_transfer", bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Organization-Id", p.OrganizationID)
	req.Header.Set("X-User-Id", p.SubjectID)
	req.Header.Set("X-Request-Id", p.RequestID)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != want {
		t.Fatalf("transfer want %d got %d %s", want, w.Code, w.Body)
	}
	if want != 200 {
		if want == 403 && strings.TrimSpace(w.Body.String()) != `{"code":"forbidden"}` {
			t.Fatal(w.Body)
		}
		return ""
	}
	var out struct {
		transferRequest
		Allowed  bool   `json:"allowed"`
		Revision string `json:"authorization_revision"`
	}
	if strictjson.Decode(w.Body, 16<<10, &out) != nil || !out.Allowed || out.transferRequest != input || len(out.Revision) != 64 {
		t.Fatal("invalid receipt")
	}
	return out.Revision
}
