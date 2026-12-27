package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"time"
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
		Source string
		Models []struct {
			ModelID   string `json:"model_id"`
			Operation string
			Unit      string
		}
	}
	if json.Unmarshal(data, &catalog) != nil || catalog.Source != "google" || catalog.Models == nil {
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
	var reply struct {
		Source    string
		ModelID   string `json:"model_id"`
		Operation string
		Status    string
		Unit      string
		Count     int
		Amount    json.RawMessage
		Reason    json.RawMessage
		Items     json.RawMessage
	}
	if json.Unmarshal(data, &reply) != nil || reply.Source != "google" || reply.Operation != op ||
		reply.ModelID != model || reply.Unit != "USD" || reply.Count != count || reply.Items != nil {
		return out, ErrUnavailable
	}
	switch reply.Status {
	case "unknown":
		var reason string
		if string(reply.Amount) != "null" || json.Unmarshal(reply.Reason, &reason) != nil || reason == "" {
			return out, ErrUnavailable
		}
		out.Reason = "estimate_unavailable"
		if reason == "rate_unknown" || reason == "price_table_expired" {
			out.Reason = reason
		}
	case "estimated":
		var amount string
		if string(reply.Reason) != "null" || json.Unmarshal(reply.Amount, &amount) != nil || !positiveAmount.MatchString(amount) {
			return out, ErrUnavailable
		}
		out.AmountUSD = &amount
	default:
		return out, ErrUnavailable
	}
	return out, nil
}
