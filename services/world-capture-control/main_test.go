package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWorldCaptureControlMCPAndHealthAndLeaseProxy(t *testing.T) {
	t.Setenv("STATION_RUNTIME_URL", "http://127.0.0.1:5056")
	srv := newWorldCaptureServer()
	if srv.LeaseProxy == nil {
		t.Fatal("expected LeaseProxy to be configured from STATION_RUNTIME_URL")
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"world-capture"`) {
		t.Fatalf("unexpected healthz: %d %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"worldcapture.reconstruct"`) {
		t.Fatalf("expected worldcapture.reconstruct, got %d %s", w.Code, w.Body.String())
	}
}
