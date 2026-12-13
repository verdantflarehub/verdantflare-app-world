package operatorcontrol

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	holdProxyPrefix   = "/api/v1/holds"
	schedulerHoldPath = "/internal/v1/gpu-scheduler/holds"
)

// handleHolds forwards exclusive card hold routes to :5056 with the operator as the
// holder. The holder is forced on create and in queries; :5056 additionally limits a
// consumer to its own holds.
func (s *Server) handleHolds(w http.ResponseWriter, r *http.Request) {
	p := s.LeaseProxy
	if p == nil || p.SchedulerURL == "" {
		writeErr(w, http.StatusServiceUnavailable, "LEASE_PROXY_UNAVAILABLE", "lease proxy not configured")
		return
	}
	if !s.hasValidStudioBearer(r) {
		writeErr(w, http.StatusForbidden, "PERMISSION_DENIED", "service bearer required")
		return
	}
	tail := strings.Trim(strings.TrimPrefix(r.URL.Path, holdProxyPrefix), "/")
	parts := strings.Split(tail, "/")
	upstream, query := "", url.Values{}
	switch {
	case tail == "" && r.Method == http.MethodPost:
		upstream = schedulerHoldPath
	case tail == "" && r.Method == http.MethodGet:
		upstream = schedulerHoldPath
		query.Set("holder_app_id", p.HolderAppID)
		if st := r.URL.Query().Get("state"); st != "" && len(st) <= 64 {
			query.Set("state", st)
		}
	case tail == "suggest" && r.Method == http.MethodGet:
		upstream = schedulerHoldPath + "/suggest"
		query.Set("holder_app_id", p.HolderAppID)
		if ck := r.URL.Query().Get("config_key"); len(ck) <= 256 {
			query.Set("config_key", ck)
		}
	case len(parts) == 1 && r.Method == http.MethodGet && leaseIDPattern.MatchString(parts[0]):
		upstream = schedulerHoldPath + "/" + parts[0]
		query.Set("series", "false")
	case len(parts) == 2 && r.Method == http.MethodPost && parts[1] == "release" && leaseIDPattern.MatchString(parts[0]):
		upstream = schedulerHoldPath + "/" + parts[0] + "/release"
	default:
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "unsupported hold route")
		return
	}
	var body []byte
	if r.Method == http.MethodPost {
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxLeaseBodyBytes+1))
		if err != nil || len(raw) > maxLeaseBodyBytes {
			writeErr(w, http.StatusBadRequest, "INVALID_REQUEST", "hold body too large or unreadable")
			return
		}
		var doc map[string]any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&doc); err != nil || doc == nil || dec.More() {
			writeErr(w, http.StatusBadRequest, "INVALID_REQUEST", "hold body must be one JSON object")
			return
		}
		if holder, ok := doc["holder_app_id"]; ok {
			if hs, _ := holder.(string); hs != p.HolderAppID {
				writeErr(w, http.StatusForbidden, "CALLER_IDENTITY_MISMATCH", "holder_app_id is fixed to the operator application")
				return
			}
		}
		if upstream == schedulerHoldPath {
			doc["holder_app_id"] = p.HolderAppID
		}
		if body, err = json.Marshal(doc); err != nil {
			writeErr(w, http.StatusBadRequest, "INVALID_REQUEST", "hold body unencodable")
			return
		}
	}
	tok, err := p.bearer()
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "LEASE_PROXY_UNAVAILABLE", err.Error())
		return
	}
	target := p.SchedulerURL + upstream
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, bytes.NewReader(body))
	if err != nil {
		writeErr(w, http.StatusBadGateway, "SCHEDULER_UNAVAILABLE", "invalid scheduler request")
		return
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-GPU-Holder-App-Id", p.HolderAppID)
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "SCHEDULER_UNAVAILABLE", "scheduler unreachable")
		return
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(out)
}
