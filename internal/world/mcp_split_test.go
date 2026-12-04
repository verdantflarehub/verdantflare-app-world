package world_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/verdantflarehub/verdantflare-app-world/internal/dashboard"
	"github.com/verdantflarehub/verdantflare-app-world/internal/world"
)

func TestWorldAndWorldMCPToolsDisjoint(t *testing.T) {
	worldTools := world.MCPTools()
	jobTools := world.ReconstructMCPTools()

	if len(jobTools) != 5 {
		t.Fatalf("expected 5 reconstruct tools, got %d", len(jobTools))
	}
	jobSet := map[string]bool{}
	for _, tool := range jobTools {
		jobSet[tool.Name] = true
	}
	for _, want := range []string{"world.reconstruct", "world.job_status", "world.job_cancel", "world.job_result", "world.publish"} {
		if !jobSet[want] {
			t.Fatalf("missing job tool %s", want)
		}
	}
	for _, tool := range worldTools {
		if jobSet[tool.Name] {
			t.Fatalf("app-world MCPTools must not expose job tool %s", tool.Name)
		}
	}
	if len(worldTools) == 0 {
		t.Fatal("expected non-empty content tools on app-world")
	}
}

func TestDashboardNativeWorldMCPAndNoStringReplaceRoute(t *testing.T) {
	dir := t.TempDir()
	indexHTML := []byte("<!doctype html><html><body>World MCP</body></html>\n")
	if err := os.WriteFile(filepath.Join(dir, "index.html"), indexHTML, 0o644); err != nil {
		t.Fatal(err)
	}
	htmlSum := sha256.Sum256(indexHTML)
	indexRaw, _ := json.Marshal(map[string]any{
		"schemaVersion": 1,
		"files": map[string]string{
			"index.html": hex.EncodeToString(htmlSum[:]),
		},
	})
	if err := os.WriteFile(filepath.Join(dir, "asset-index.json"), indexRaw, 0o644); err != nil {
		t.Fatal(err)
	}
	idxSum := sha256.Sum256(indexRaw)
	declRaw, _ := json.Marshal(map[string]any{
		"schemaVersion": 1,
		"appId":         "world-mcp",
		"appVersion":    "0.1.0",
		"dashboard": map[string]any{
			"entryRef":             "dashboard/index.html",
			"artifactDigest":       "sha256:" + hex.EncodeToString(idxSum[:]),
			"adapter":              "wujie",
			"sdkMajor":             1,
			"minimumSdkVersion":    "1.1.0",
			"requiredCapabilities": []string{"app.request", "navigation.read", "navigation.open"},
			"optionalCapabilities": []string{"theme.read", "locale.read"},
			"appApiPolicyRef":      "world-mcp-jobs-v1",
			"keepAlive":            false,
		},
	})
	if err := os.WriteFile(filepath.Join(dir, "dashboard-declaration.json"), declRaw, 0o644); err != nil {
		t.Fatal(err)
	}

	loaded, err := dashboard.LoadForApp(dir, "world-mcp", "0.1.0")
	if err != nil {
		t.Fatalf("LoadForApp(world-mcp) failed: %v", err)
	}
	tok := strings.Repeat("t", 40)
	h, err := loaded.Handler(tok)
	if err != nil {
		t.Fatal(err)
	}

	addHeaders := func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-User-Id", uuid.Must(uuid.NewV7()).String())
		req.Header.Set("X-Organization-Id", uuid.Must(uuid.NewV7()).String())
		req.Header.Set("X-Request-Id", uuid.Must(uuid.NewV7()).String())
	}

	// Native declaration works.
	req := httptest.NewRequest(http.MethodGet, "/internal/dashboard/declaration", nil)
	addHeaders(req)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"appId":"world-mcp"`) {
		t.Fatalf("unexpected declaration response: %d %s", rec.Code, rec.Body.String())
	}

	// Removed string-replacement endpoint must return 404.
	reqOld := httptest.NewRequest(http.MethodGet, "/internal/dashboard/world-mcp-declaration", nil)
	addHeaders(reqOld)
	recOld := httptest.NewRecorder()
	h.ServeHTTP(recOld, reqOld)
	if recOld.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for removed world-mcp-declaration, got %d", recOld.Code)
	}

	// world-mcp has no navigation declaration -> 404.
	reqNav := httptest.NewRequest(http.MethodGet, "/internal/dashboard/navigation", nil)
	addHeaders(reqNav)
	recNav := httptest.NewRecorder()
	h.ServeHTTP(recNav, reqNav)
	if recNav.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for absent world-mcp navigation, got %d", recNav.Code)
	}
}
