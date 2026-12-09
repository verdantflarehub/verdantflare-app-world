package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWorldMirrorControlToolName(t *testing.T) {
	srv := newWorldMirrorServer()
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":"1","method":"tools/list"}`)))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"worldmirror.reconstruct"`) {
		t.Fatalf("expected worldmirror.reconstruct, got %d %s", w.Code, w.Body.String())
	}
}
