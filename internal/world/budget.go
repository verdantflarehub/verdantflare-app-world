package world

import (
	"bytes"
	"encoding/json"
	"errors"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	"github.com/verdantflarehub/verdantflare-app-world/internal/strictjson"
)

type budgetRequest struct {
	Tool      string         `json:"tool"`
	Arguments map[string]any `json:"arguments"`
}

func decodeBudget(data []byte) (budgetRequest, error) {
	var envelope map[string]any
	var r budgetRequest
	if _, err := strictjson.ReadValue(bytes.NewReader(data), MaxManifestBytes); err != nil {
		return r, invalidQuote("arguments")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if d.Decode(&envelope) != nil {
		return r, invalidQuote("arguments")
	}
	for key := range envelope {
		if key != "tool" && key != "arguments" {
			return r, invalidQuote("arguments")
		}
	}
	r.Tool, _ = envelope["tool"].(string)
	r.Arguments, _ = envelope["arguments"].(map[string]any)
	return r, nil
}

type worldQuote struct {
	Tool        string         `json:"tool"`
	EstimatedAt time.Time      `json:"estimated_at"`
	Basis       map[string]any `json:"basis"`
	Status      string         `json:"status"`
	Items       []quoteItem    `json:"items"`
	Reason      *string        `json:"reason"`
	Points      *string        `json:"points"`
}
type quoteItem struct {
	Source string  `json:"source"`
	Unit   string  `json:"unit"`
	Amount *string `json:"amount"`
}

func (q *worldQuote) unknown(source, unit, reason string) {
	q.Status = "unknown"
	q.Items = []quoteItem{{source, unit, nil}}
	q.Reason = &reason
}

type quoteError struct{ code, path string }

func (e quoteError) Error() string { return e.code }
func (e quoteError) Unwrap() error {
	if e.code == "tool_not_found" {
		return ErrNotFound
	}
	return ErrInvalid
}
func invalidQuote(path string) error { return quoteError{"invalid_argument", path} }

func quotePath(err error) string {
	var v *jsonschema.ValidationError
	if !errors.As(err, &v) {
		return "arguments"
	}
	path := "arguments"
	for _, part := range v.InstanceLocation {
		path += "." + part
	}
	if r, ok := v.ErrorKind.(*kind.Required); ok && len(r.Missing) > 0 {
		return path + "." + r.Missing[0]
	}
	if len(v.Causes) == 1 {
		return quotePath(v.Causes[0])
	}
	return path
}

// Only include public metering dimensions, never locators or user text.
// This estimator cannot reach a job queue, provider submission or live scene.
func estimateWorld(r budgetRequest) (worldQuote, error) {
	a := r.Arguments
	b := map[string]any{"count": 1}
	q := worldQuote{Tool: r.Tool, EstimatedAt: time.Now().UTC(), Basis: b, Status: "free", Items: []quoteItem{}}
	schemas, err := budgetSchemas()
	if err != nil {
		return q, ErrDependency
	}
	if r.Tool == "" {
		return q, invalidQuote("tool")
	}
	schema, ok := schemas[r.Tool]
	if !ok {
		return q, quoteError{"tool_not_found", "tool"}
	}
	if a == nil {
		return q, invalidQuote("arguments")
	}
	if err := rejectedBudgetField(a); err != nil {
		return q, err
	}
	if err := schema.Validate(a); err != nil {
		if r.Tool == "world.analyze" || r.Tool == "world.draft" {
			mode, _ := a["mode"].(string)
			fields, ok := quoteModeFields()[r.Tool][mode]
			if !ok {
				return q, invalidQuote("arguments.mode")
			}
			for _, field := range fields {
				if _, present := a[field]; !present {
					return q, invalidQuote("arguments." + field)
				}
			}
		}
		return q, invalidQuote(quotePath(err))
	}
	mode, _ := a["mode"].(string)
	if mode != "" {
		b["mode"] = mode
	}
	switch r.Tool {
	case "world.analyze":
		switch mode {
		case "submit":
			b["model_id"] = a["model_id"]
			b["prompt_target_count"] = len(a["prompt_targets"].([]any))
			q.unknown("google", "USD", "Media duration and downstream association, prompt and result batches are unknown.")
		case "retry":
			q.unknown("google", "USD", "Remaining observation and downstream retry steps depend on the failed task.")
		}
	case "world.reconstruct":
		b["route"] = a["route"]
		b["input_count"] = len(a["input_file_ids"].([]any))
		q.unknown("world", "gpu_minutes", "Reconstruction runtime depends on the input media and selected route.")
	case "world.stage.open", "world.stage.enhancer.set", "world.stage.record_take", "world.stage.replay_render", "world.stage.sequence_lights":
		q.unknown("world", "gpu_minutes", "Stage runtime and GPU throughput are unknown.")
		switch r.Tool {
		case "world.stage.record_take":
			var frames struct {
				Start *int64 `json:"start_frame"`
				End   *int64 `json:"end_frame"`
			}
			data, _ := json.Marshal(a)
			if json.Unmarshal(data, &frames) != nil {
				return q, invalidQuote("arguments")
			}
			if count, ok := a["frame_count"]; ok {
				if frames.Start != nil || frames.End != nil {
					return q, invalidQuote("arguments.frame_count")
				}
				b["frame_count"] = count
			} else if frames.Start != nil && frames.End != nil {
				if *frames.End < *frames.Start {
					return q, invalidQuote("arguments.end_frame")
				}
				b["frame_count"] = uint64(*frames.End-*frames.Start) + 1
			}
		case "world.stage.sequence_lights":
			b["fps"] = 24
			if fps, ok := a["fps"]; ok {
				b["fps"] = fps
			}
			b["frame_count"] = a["duration_frames"]
		case "world.stage.replay_render":
			b["quality_profile"] = "master"
		}
	case "world.stage.status":
		if a["keepalive"] == true {
			q.unknown("world", "gpu_minutes", "Additional live session duration is unknown.")
		}
	case "world.stage.close", "world.stage.control_light", "world.stage.set_camera", "world.stage.transfer_director":
		b["live_control"] = true
	case "world.job_status", "world.job_cancel", "world.job_result", "world.publish",
		"world.register", "world.get", "world.list", "world.commit_status", "world.grant", "world.revoke",
		"world.draft", "world.review_open", "world.review_append", "world.review_status", "world.stage.list", "world.stage.replay_status":
		// These metadata operations start no paid processing.
	default:
		return q, quoteError{"tool_not_found", "tool"}
	}
	return q, nil
}
