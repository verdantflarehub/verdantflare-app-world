package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWorldDLSS5ControlToolName(t *testing.T) {
	srv := newWorldDLSS5Server()
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":"1","method":"tools/list"}`)))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"worlddlss5.enhance"`) {
		t.Fatalf("expected worlddlss5.enhance, got %d %s", w.Code, w.Body.String())
	}
}
