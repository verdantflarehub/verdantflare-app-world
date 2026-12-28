package analysis

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/verdantflarehub/verdantflare-app-world/internal/strictjson"
)

const budgetPath = "/v1/budget"

var ErrQuoteForbidden = errors.New("observation quote access denied")

// ObservationQuote excludes source identifiers, media and downstream batches.
// Association, typed results and prompts depend on observations not yet available.
type ObservationQuote struct {
	Visual    int
	Audio     int
	AmountUSD *string
	Reason    string
}

// QuoteObservations accepts authorized metadata, never a provider payload.
// A price for the known observation count is not a whole-pipeline estimate.
func (c *GoogleChannel) QuoteObservations(ctx context.Context, org, model string, source Source) (ObservationQuote, error) {
	var out ObservationQuote
	if !validUUID(org) || !identifier.MatchString(model) {
		return out, ErrInvalid
	}
	plan, err := PlanSource(source)
	if err != nil {
		return out, err
	}
	for _, step := range plan.Steps {
		switch step.Kind {
		case "visual":
			out.Visual++
		case "audio":
			out.Audio++
		}
	}
	count := len(plan.Steps)
	// The channel supports at most 12 calls per quote. Do not extrapolate rates.
	if count > 12 {
		out.Reason = "estimate_unavailable"
		return out, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	// The analysis token has its own catalog. Never price a model exposed only
	// to Image or Video, or reuse an earlier organization's result.
	const op = "world.analyze"
	data, err := c.request(ctx, org, "POST", budgetPath, []byte(`{"action":"list","operation":"world.analyze"}`))
	if err != nil {
		return out, err
	}
	var catalog struct {
		Source string `json:"source"`
		Models []struct {
			ModelID   string `json:"model_id"`
			Operation string `json:"operation"`
			Unit      string `json:"unit"`
		} `json:"models"`
	}
	if strictjson.Decode(bytes.NewReader(data), int64(len(data)), &catalog) != nil || catalog.Source != "google" || catalog.Models == nil {
		return out, ErrUnavailable
	}
	found := false
	for _, row := range catalog.Models {
		if row.ModelID != model {
			continue
		}
		if found || row.Operation != op || row.Unit != "USD" {
			return out, ErrUnavailable
		}
		found = true
	}
	if !found {
		out.Reason = "estimate_unavailable"
		return out, nil
	}
	body, err := json.Marshal(map[string]any{"model_id": model, "action": "quote", "operation": op, "count": count, "spec": struct{}{}})
	if err != nil {
		return out, ErrInvalid
	}
	data, err = c.request(ctx, org, "POST", budgetPath, body)
	if err != nil {
		return out, err
	}
	// The transport rejects identical duplicate keys. Use exact lookups here
	// because struct unmarshalling also treats "Amount" as "amount".
	var reply map[string]json.RawMessage
	if json.Unmarshal(data, &reply) != nil || len(reply) != 8 {
		return out, ErrUnavailable
	}
	for key, expected := range map[string]string{"source": "google", "model_id": model, "operation": op, "unit": "USD"} {
		var actual string
		if json.Unmarshal(reply[key], &actual) != nil || actual != expected {
			return out, ErrUnavailable
		}
	}
	var quoted int
	var status string
	if json.Unmarshal(reply["count"], &quoted) != nil || quoted != count || json.Unmarshal(reply["status"], &status) != nil {
		return out, ErrUnavailable
	}
	switch status {
	case "unknown":
		var reason string
		if string(reply["amount"]) != "null" || json.Unmarshal(reply["reason"], &reason) != nil || reason == "" {
			return out, ErrUnavailable
		}
		out.Reason = "estimate_unavailable"
		if reason == "rate_unknown" || reason == "price_table_expired" {
			out.Reason = reason
		}
	case "estimated":
		var amount string
		if string(reply["reason"]) != "null" || json.Unmarshal(reply["amount"], &amount) != nil || !positiveAmount.MatchString(amount) {
			return out, ErrUnavailable
		}
		out.AmountUSD = &amount
	default:
		return out, ErrUnavailable
	}
	return out, nil
}
