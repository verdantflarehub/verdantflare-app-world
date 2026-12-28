package world

import (
	"context"
	"net/http"
	"testing"
)

type routeTransport func(*http.Request) (*http.Response, error)

func (f routeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestBudgetVerifiedGPU(t *testing.T) {
	calls := 0
	svc := &Service{stage: &StageDelegate{base: "https://world-mcp-server.verdantflare-app.svc.cluster.local:8443", token: "test", client: &http.Client{Transport: routeTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != "GET" || r.URL.RequestURI() != "/healthz" || r.Header.Get("Authorization") != "Bearer test" || r.Body != nil {
			t.Fatal("unexpected request")
		}
		return &http.Response{StatusCode: 204, Header: http.Header{"X-World-Local-Routes": []string{"route_a,stage"}}, Body: http.NoBody}, nil
	})}}}
	for _, c := range []struct {
		tool, route string
		free        bool
	}{{"world.reconstruct", "route_a", true}, {"world.reconstruct", "route_b", false}, {"world.stage.record_take", "", true},
		{"world.stage.enhancer.set", "", true}, {"world.stage.replay_render", "", false}} {
		q := worldQuote{Basis: map[string]any{"frame_count": 48}}
		q.unknown("world", "gpu_minutes", "unknown")
		svc.applyLocalGPU(context.Background(), budgetRequest{c.tool, map[string]any{"route": c.route}}, &q)
		if (q.Status == "free") != c.free || q.Points != nil || q.Items == nil || (len(q.Items) == 0) != c.free || (q.Reason == nil) != c.free || q.Basis["frame_count"] != 48 {
			t.Fatal(c.tool, q)
		}
	}
	svc.stage.base = "https://other.invalid"
	if svc.stage.confirmsLocal(context.Background(), "stage") || calls != 5 {
		t.Fatal("unverified target")
	}
}
