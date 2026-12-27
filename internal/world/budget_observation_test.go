package world

import (
	"github.com/verdantflarehub/verdantflare-app-world/internal/analysis"
	"strings"
	"testing"
)

func TestObservationQuoteReason(t *testing.T) {
	for _, code := range []string{"rate_unknown", "price_table_expired", "estimate_unavailable", "private diagnostic"} {
		q := worldQuote{Basis: map[string]any{}}
		q.unknown("google", "USD", "fallback")
		q.applyObservationQuote(analysis.ObservationQuote{Visual: 2, Audio: 1, Reason: code})
		if q.Status != "unknown" || q.Items[0].Amount != nil || q.Points != nil || q.Basis["observation_subtotal"] != nil || q.Reason == nil {
			t.Fatal(q)
		}
		if code == "private diagnostic" {
			if *q.Reason != "fallback" {
				t.Fatal(*q.Reason)
			}
		} else if !strings.HasPrefix(*q.Reason, code+":") {
			t.Fatal(*q.Reason)
		}
	}
	q := worldQuote{Basis: map[string]any{}}
	q.unknown("google", "USD", "fallback")
	amount := "0.12"
	q.applyObservationQuote(analysis.ObservationQuote{AmountUSD: &amount})
	if q.Status != "partial" || q.Items[0].Amount != nil || q.Basis["observation_subtotal"].(quoteItem).Amount != &amount {
		t.Fatal(q)
	}
}
