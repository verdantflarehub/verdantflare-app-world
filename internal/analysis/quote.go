package analysis

import (
	"context"
	"encoding/json"
	"time"
)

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
	body, err := json.Marshal(map[string]any{"model_id": model, "capability": "analysis", "count": count})
	if err != nil {
		return out, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	data, err := c.request(ctx, org, "POST", "/v1/budget", body)
	if err != nil {
		return out, err
	}
	var reply struct {
		Unit   string
		Count  int
		Amount *string
		Reason string
	}
	if json.Unmarshal(data, &reply) != nil || reply.Unit != "USD" || reply.Count != count {
		return out, ErrUnavailable
	}
	if reply.Amount == nil {
		out.Reason = "estimate_unavailable"
		if reply.Reason == "rate_unknown" || reply.Reason == "price_table_expired" {
			out.Reason = reply.Reason
		}
		return out, nil
	}
	if !positiveAmount.MatchString(*reply.Amount) || reply.Reason != "" {
		return out, ErrUnavailable
	}
	out.AmountUSD = reply.Amount
	return out, nil
}
