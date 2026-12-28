package world

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/verdantflarehub/verdantflare-app-world/internal/buildinfo"
	"github.com/verdantflarehub/verdantflare-app-world/internal/mcprpc"
)

//go:embed mcp_schemas.json
var generatedTools []byte

type MCPTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

var reconstructToolNames = map[string]bool{
	"world.reconstruct": true,
	"world.job_status":  true,
	"world.job_cancel":  true,
	"world.job_result":  true,
	"world.publish":     true,
}

// StageToolRoutes maps every L1 live-stage MCP tool to its explicit private
// world-mcp-server route. The mapping is spelled out because
// world.stage.enhancer.set contains three dots; no implicit dot-to-slash
// conversion is allowed.
var StageToolRoutes = map[string]string{
	"world.stage.open":            "/internal/v1/world/stage/open",
	"world.stage.list":            "/internal/v1/world/stage/list",
	"world.stage.status":          "/internal/v1/world/stage/status",
	"world.stage.control_light":   "/internal/v1/world/stage/control_light",
	"world.stage.sequence_lights": "/internal/v1/world/stage/sequence_lights",
	"world.stage.set_camera":      "/internal/v1/world/stage/set_camera",
	"world.stage.enhancer.set":    "/internal/v1/world/stage/enhancer/set",
	"world.stage.record_take":     "/internal/v1/world/stage/record_take",
	"world.stage.close":           "/internal/v1/world/stage/close",
	"world.stage.replay_render":   "/internal/v1/world/stage/replay_render",
	"world.stage.replay_status":   "/internal/v1/world/stage/replay_status",
	// transfer_director: the current director hands the exclusive seat to another user (A23).
	"world.stage.transfer_director": "/internal/v1/world/stage/transfer_director",
}

// StageHTTPActions are the fifteen same-origin stage facade actions served by
// app-world (POST /api/v1/world/stage/{action}) and executed by
// world-mcp-server (POST /internal/v1/world/stage/{action}). The three WebRTC
// signaling actions have no MCP tool.
var StageHTTPActions = []string{
	"open", "list", "status", "control_light", "sequence_lights", "set_camera", "enhancer/set",
	"webrtc/session", "webrtc/ice", "webrtc/close", "record_take", "close", "replay_render",
	// backdrop: read-only L0 preview description of a set revision (no session, no GPU).
	"backdrop",
	// replay_status: read-only L2 replay job progress and published outputs.
	"replay_status",
	// transfer_director: hand the director seat over; seat_generation bumps on both sides.
	"transfer_director",
}

// worldMCPOwned reports whether a tool belongs exclusively to world-mcp.
func worldMCPOwned(name string) bool {
	_, stage := StageToolRoutes[name]
	return reconstructToolNames[name] || stage
}

func allEmbeddedMCPTools() []MCPTool {
	var tools []MCPTool
	if json.Unmarshal(generatedTools, &tools) != nil {
		panic("invalid embedded MCP tool schema")
	}
	return tools
}

// MCPTools returns only app-world's content and review tools. Reconstruction
// job tools and world.stage.* tools belong exclusively to the independent
// world-mcp application.
func MCPTools() []MCPTool {
	all := allEmbeddedMCPTools()
	out := make([]MCPTool, 0, len(all))
	for _, tool := range all {
		if !worldMCPOwned(tool.Name) {
			out = append(out, tool)
		}
	}
	return append(out, worldBudgetTool(all))
}

// Register once on app-world. The independent stage and reconstruction
// server retains its own execution tools without a duplicate tool name.
func worldBudgetTool(targets []MCPTool) MCPTool {
	names := make([]string, 0, len(targets))
	for _, target := range targets {
		names = append(names, target.Name)
	}
	return MCPTool{Name: "world.budget", Description: "Read-only estimate for a World operation. Supply business arguments without execution keys or price limits. Unknown charges are null.", InputSchema: map[string]any{
		"type": "object", "additionalProperties": false, "required": []string{"tool", "arguments"},
		"properties": map[string]any{"tool": map[string]any{"type": "string", "enum": names}, "arguments": map[string]any{"type": "object"}},
	}}
}

// ReconstructMCPTools returns the five 3D reconstruction job tools owned by
// world-mcp-server.
func ReconstructMCPTools() []MCPTool {
	all := allEmbeddedMCPTools()
	out := make([]MCPTool, 0, len(reconstructToolNames))
	for _, tool := range all {
		if reconstructToolNames[tool.Name] {
			out = append(out, tool)
		}
	}
	return out
}

// StageMCPTools returns the nine world.stage.* tools owned by world-mcp-server.
func StageMCPTools() []MCPTool {
	all := allEmbeddedMCPTools()
	out := make([]MCPTool, 0, len(StageToolRoutes))
	for _, tool := range all {
		if _, ok := StageToolRoutes[tool.Name]; ok {
			out = append(out, tool)
		}
	}
	return out
}

// WorldMCPTools returns every tool registered by world-mcp-server: the five
// reconstruction job tools followed by the nine stage tools.
func WorldMCPTools() []MCPTool {
	return append(ReconstructMCPTools(), StageMCPTools()...)
}

// MCPHandler shares HTTP parsing and persistent operations.
func (s *Service) MCPHandler(token string, _ ...string) (http.Handler, error) {
	h, e := s.HTTPHandler(token)
	if e != nil {
		return nil, e
	}
	wanted := sha256.Sum256([]byte("Bearer " + token))
	tools := MCPTools()
	routes := map[string]string{}
	for _, tool := range tools {
		routes[tool.Name] = "/internal/v1/" + strings.Replace(tool.Name, ".", "/", 1)
	}
	for _, action := range []string{"open", "append", "status"} {
		routes["world.review_"+action] = "/internal/v1/world/review/" + action
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		var empty mcprpc.Request
		p := Principal{OrganizationID: r.Header.Get("X-Organization-Id"), SubjectID: r.Header.Get("X-User-Id"), RequestID: r.Header.Get("X-Request-Id")}
		actual := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		for _, key := range []string{"Authorization", "X-Organization-Id", "X-User-Id", "X-Request-Id"} {
			if len(r.Header.Values(key)) != 1 {
				mcprpc.Reject(w, r, empty, 403, -32000, "Forbidden")
				return
			}
		}
		if !p.Valid() || subtle.ConstantTimeCompare(wanted[:], actual[:]) != 1 {
			mcprpc.Reject(w, r, empty, 403, -32000, "Forbidden")
			return
		}
		mt, _, e := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if r.Method != "POST" || r.URL.RawQuery != "" || mt != "application/json" || e != nil || r.Header.Get("Content-Encoding") != "" {
			mcprpc.Reject(w, r, empty, 400, -32600, "Invalid request")
			return
		}
		request, e := mcprpc.Decode(r.Body)
		if e != nil {
			mcprpc.Reject(w, r, empty, 400, -32700, "Invalid JSON-RPC request")
			return
		}
		w.Header().Set("X-Request-Id", p.RequestID)
		if mcprpc.Common(w, request, "verdantflare-app-world", buildinfo.Version) {
			return
		}
		switch request.Method {
		case "tools/list":
			if len(request.ID) == 0 {
				mcprpc.Reject(w, r, request, 400, -32600, "Request ID required")
				return
			}
			mcprpc.Result(w, request, map[string]any{"tools": tools})
		case "tools/call":
			name, fields, args, e := request.Call()
			if e != nil {
				mcprpc.Reject(w, r, request, 400, -32602, "Invalid tool parameters")
				return
			}
			path, ok := routes[name]
			if !ok {
				mcprpc.Reject(w, r, request, 404, -32601, "Unknown tool")
				return
			}
			if mcprpc.RejectBudgetFields(w, request, name, fields) {
				return
			}
			inner := r.Clone(r.Context())
			inner.Header.Set("X-Review-Origin", "agent")
			inner.URL.Path = path
			inner.Body = io.NopCloser(bytes.NewReader(args))
			inner.ContentLength = int64(len(args))
			out := &capture{headers: make(http.Header), status: 200}
			h.ServeHTTP(out, inner)
			data := json.RawMessage(out.body.Bytes())
			if !json.Valid(data) {
				mcprpc.Reject(w, r, request, 503, -32603, "Service response unavailable")
				return
			}
			// Preserve the business HTTP status from the internal handler. The
			// structured MCP result remains available to callers, while the
			// aggregate gateway can keep authentication, conflict and dependency
			// errors observable to Web and desktop clients.
			if out.status >= 400 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(out.status)
			}
			mcprpc.Result(w, request, map[string]any{"content": []map[string]string{{"type": "text", "text": out.body.String()}}, "structuredContent": data, "isError": out.status >= 400})
		default:
			mcprpc.Reject(w, r, request, 404, -32601, "Method not found")
		}
	}), nil
}

type capture struct {
	headers http.Header
	body    bytes.Buffer
	status  int
}

func (c *capture) Header() http.Header         { return c.headers }
func (c *capture) WriteHeader(status int)      { c.status = status }
func (c *capture) Write(b []byte) (int, error) { return c.body.Write(b) }
