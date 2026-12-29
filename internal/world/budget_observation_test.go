package world

import (
	"github.com/verdantflarehub/verdantflare-app-world/internal/analysis"
	"reflect"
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
	for _, amount := range []string{"0", "0.000050", "0.12"} {
		q := worldQuote{Basis: map[string]any{}}
		q.unknown("google", "USD", "fallback")
		q.applyObservationQuote(analysis.ObservationQuote{AmountUSD: &amount})
		if q.Status != "partial" || q.Reason == nil || *q.Reason == "" || q.Points != nil || len(q.Items) != 2 ||
			!reflect.DeepEqual(q.Items[0], quoteItem{"google", "USD", &amount}) || q.Items[1] != (quoteItem{"google", "USD", nil}) ||
			!reflect.DeepEqual(q.Basis["observation_subtotal"], q.Items[0]) {
			t.Fatal(q)
		}
	}
}
