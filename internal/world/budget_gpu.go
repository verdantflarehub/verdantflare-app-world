package world

import (
	"context"
	"net/http"
	"strings"
	"time"
)

// Only the pinned internal backend receives the existing service token.
// No project, user, media, or task metadata is needed for this probe.
func (d *StageDelegate) confirmsLocal(ctx context.Context, route string) bool {
	if d == nil || d.base != "https://world-mcp-server.verdantflare-app.svc.cluster.local:8443" || d.token == "" || d.client == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.base+"/healthz", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+d.token)
	resp, err := d.client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || len(resp.Header.Values("X-World-Local-Routes")) != 1 {
		return false
	}
	for _, value := range strings.Split(resp.Header.Get("X-World-Local-Routes"), ",") {
		if value == route && route != "" {
			return true
		}
	}
	return false
}

func (s *Service) applyLocalGPU(ctx context.Context, r budgetRequest, q *worldQuote) {
	if q.Status != "unknown" || len(q.Items) != 1 || q.Items[0].Source != "world" || q.Items[0].Unit != "gpu_minutes" {
		return
	}
	var route string
	switch r.Tool {
	case "world.reconstruct":
		route, _ = r.Arguments["route"].(string)
	case "world.stage.replay_render", "world.stage.enhancer.set":
		route = "replay"
	case "world.stage.record_take", "world.stage.sequence_lights", "world.stage.status", "world.stage.open":
		route = "stage"
	default:
		return
	}
	if s.stage.confirmsLocal(ctx, route) {
		q.Status = "free"
		q.Items = []quoteItem{}
		q.Reason = nil
	}
}
