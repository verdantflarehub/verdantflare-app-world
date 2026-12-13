package world

// Same-origin L1 live-stage facade (design world-mcp-architecture.live-stage-ue5
// §5.3, §5.4). app-world never owns stage state: each of the twelve exact
// POST /api/v1/world/stage/{action} routes is re-authenticated with the
// trusted host identity and delegated to world-mcp-server's private
// /internal/v1/world/stage/{action} route. Content tables are never touched
// and upstream addresses never reach the browser.

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/verdantflarehub/verdantflare-app-world/internal/strictjson"
)

const (
	// StageSignalingMaxBody bounds WebRTC signaling JSON (offer SDP / ICE).
	StageSignalingMaxBody = 64 << 10
	// StageControlMaxBody bounds every other stage request.
	StageControlMaxBody  = 256 << 10
	stageResponseMaxBody = 4 << 20
	// StageProtocolHeader marks responses produced by a stage-aware
	// world-mcp-server; its absence means version skew.
	StageProtocolHeader = "X-World-Stage-Protocol"
	StageProtocolValue  = "stage-http/v1"
)

var stageForbiddenBodyKeys = []string{"organization_id", "subject_id", "user_id", "token", "endpoint"}

// stageLeakPattern matches internal endpoints that must never be returned to
// the browser (Remote Control port, cluster DNS).
var stageLeakPattern = regexp.MustCompile(`(?i):30010\b|\.svc\.cluster\.local\b|\.svc:\d+`)

var stageActionSet = func() map[string]bool {
	out := map[string]bool{}
	for _, a := range StageHTTPActions {
		out[a] = true
	}
	return out
}()

// StageMaxBody returns the request body limit of a stage action.
func StageMaxBody(action string) int {
	if strings.HasPrefix(action, "webrtc/") {
		return StageSignalingMaxBody
	}
	return StageControlMaxBody
}

func stageTimeout(action string) time.Duration {
	switch action {
	case "open":
		return 120 * time.Second
	case "record_take", "replay_render":
		return 60 * time.Second
	}
	return 30 * time.Second
}

// StageDelegate forwards stage requests to world-mcp-server.
type StageDelegate struct {
	base   string
	host   string
	token  string
	client *http.Client
}

// NewStageDelegate returns nil (facade fails closed with 503) when the URL or
// the optional world-mcp access token is not provisioned.
func NewStageDelegate(baseURL, token, caFile string) (*StageDelegate, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmed == "" || token == "" {
		return nil, nil
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.User != nil {
		return nil, errors.New("invalid WORLD_MCP_INTERNAL_URL")
	}
	if len(token) < 32 || strings.ContainsAny(token, " \r\n\t") {
		return nil, errors.New("WORLD_MCP_INTERNAL_TOKEN must be >= 32 non-whitespace chars")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if strings.TrimSpace(caFile) != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, errors.New("WORLD_MCP_INTERNAL_CA_FILE unreadable")
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("WORLD_MCP_INTERNAL_CA_FILE invalid")
		}
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}
	}
	return &StageDelegate{base: u.String(), host: u.Hostname(), token: token, client: &http.Client{
		Transport: transport,
		Timeout:   130 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}, nil
}

// SetStageDelegate configures the world-mcp-server stage backend.
func (s *Service) SetStageDelegate(d *StageDelegate) { s.stage = d }

func writeStageError(w http.ResponseWriter, p Principal, status int, code, message string) {
	if !ValidID(p.RequestID) {
		p.RequestID = newID()
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Request-Id", p.RequestID)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "message": message, "request_id": p.RequestID})
}

func stageBackendUnavailable(w http.ResponseWriter, p Principal) {
	writeStageError(w, p, http.StatusServiceUnavailable, "STAGE_BACKEND_UNAVAILABLE", "Live stage backend is unavailable")
}

// serveStage handles one authenticated stage facade request.
func (s *Service) serveStage(w http.ResponseWriter, r *http.Request, p Principal, action string) {
	if !stageActionSet[action] || r.URL.Path != "/api/v1/world/stage/"+action && r.URL.Path != "/internal/v1/world/stage/"+action {
		writeStageError(w, p, http.StatusNotFound, "NOT_FOUND", "Unknown stage action")
		return
	}
	limit := StageMaxBody(action)
	data, err := io.ReadAll(io.LimitReader(r.Body, int64(limit)+1))
	if err != nil || len(data) > limit {
		writeStageError(w, p, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "Stage request exceeds the bounded JSON limit")
		return
	}
	var generic any
	if strictjson.Decode(bytes.NewReader(data), int64(limit), &generic) != nil {
		writeStageError(w, p, http.StatusBadRequest, "INVALID_ARGUMENT", "Malformed JSON")
		return
	}
	body, ok := generic.(map[string]any)
	if !ok {
		writeStageError(w, p, http.StatusBadRequest, "INVALID_ARGUMENT", "Stage request must be a JSON object")
		return
	}
	for _, key := range stageForbiddenBodyKeys {
		if _, present := body[key]; present {
			writeStageError(w, p, http.StatusBadRequest, "FORBIDDEN_CLIENT_IDENTITY", "Identity and endpoints are injected by the trusted host")
			return
		}
	}
	idem := r.Header.Values("Idempotency-Key")
	if len(idem) > 1 {
		writeStageError(w, p, http.StatusBadRequest, "IDEMPOTENCY_KEY_MISMATCH", "Idempotency-Key must be supplied at most once")
		return
	}
	if len(idem) == 1 {
		if v, present := body["idempotency_key"]; present && v != idem[0] {
			writeStageError(w, p, http.StatusBadRequest, "IDEMPOTENCY_KEY_MISMATCH", "Idempotency-Key header and idempotency_key differ")
			return
		}
	}
	if s.stage == nil {
		stageBackendUnavailable(w, p)
		return
	}
	s.stage.forward(r.Context(), w, p, action, data, idem)
}

func (d *StageDelegate) forward(ctx context.Context, w http.ResponseWriter, p Principal, action string, data []byte, idem []string) {
	ctx, cancel := context.WithTimeout(ctx, stageTimeout(action))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.base+"/internal/v1/world/stage/"+action, bytes.NewReader(data))
	if err != nil {
		stageBackendUnavailable(w, p)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+d.token)
	req.Header.Set("X-Organization-Id", p.OrganizationID)
	req.Header.Set("X-User-Id", p.SubjectID)
	req.Header.Set("X-Request-Id", p.RequestID)
	if len(idem) == 1 {
		req.Header.Set("Idempotency-Key", idem[0])
	}
	resp, err := d.client.Do(req)
	if err != nil {
		stageBackendUnavailable(w, p)
		return
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, stageResponseMaxBody+1))
	if err != nil || len(raw) > stageResponseMaxBody || resp.Header.Get(StageProtocolHeader) != StageProtocolValue ||
		resp.StatusCode < 200 || resp.StatusCode > 599 || resp.StatusCode >= 300 && resp.StatusCode < 400 || !json.Valid(raw) {
		// Missing protocol marker = world-mcp-server without stage support
		// (version skew): fail closed instead of relaying an ambiguous 404.
		stageBackendUnavailable(w, p)
		return
	}
	if stageLeakPattern.Match(raw) || (d.host != "" && bytes.Contains(bytes.ToLower(raw), []byte(strings.ToLower(d.host)))) {
		stageBackendUnavailable(w, p)
		return
	}
	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		// Studio reads only the top-level code. Keep the MCP envelope for direct callers.
		var fields map[string]json.RawMessage
		var detail map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) == nil && fields["code"] == nil &&
			json.Unmarshal(fields["error"], &detail) == nil && detail["code"] != nil {
			fields["code"] = detail["code"]
			raw, err = json.Marshal(fields)
			if err != nil || len(raw) > stageResponseMaxBody {
				stageBackendUnavailable(w, p)
				return
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Request-Id", p.RequestID)
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(raw)
}
