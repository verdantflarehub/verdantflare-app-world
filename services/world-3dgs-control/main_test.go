package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWorld3DGSControlToolName(t *testing.T) {
	srv := newWorld3DGSServer()
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":"1","method":"tools/list"}`)))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"world3dgs.reconstruct"`) {
		t.Fatalf("expected world3dgs.reconstruct, got %d %s", w.Code, w.Body.String())
	}
}
