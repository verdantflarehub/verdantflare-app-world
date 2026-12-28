package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type analysisTransport func(*http.Request) (*http.Response, error)

func (f analysisTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestGoogleChannelPreservesIdentityAndDisablesRedirectAndProxy(t *testing.T) {
	r, media, _ := executorFixture(t)
	c, err := NewGoogleChannel("https://channel.internal", strings.Repeat("x", 32), "")
	if err != nil {
		t.Fatal(err)
	}
	if c.http.Transport.(*http.Transport).Proxy != nil || c.http.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("unsafe transport")
	}
	n := 0
	c.http.Transport = analysisTransport(func(req *http.Request) (*http.Response, error) {
		n++
		if req.Header.Get("X-Caller-Id") != "world-analysis" || req.Header.Get("X-Organization-Id") != execOrg || req.Header.Get("Authorization") != "Bearer "+strings.Repeat("x", 32) {
			t.Fatal("wrong execution identity")
		}
		if req.Method == "POST" {
			var body map[string]any
			if json.NewDecoder(req.Body).Decode(&body) != nil {
				t.Fatal("bad body")
			}
			if body["capability"] != "analysis" || body["idempotency_key"] != r.Request.OperationID || body["task_id"] != execTask {
				t.Fatal("frozen request changed")
			}
			if _, present := body["budget_limit"]; present {
				t.Fatal("legacy limit forwarded")
			}
			payload := body["payload"].(map[string]any)
			if payload["media"].(map[string]any)["sha256"] != r.Request.Prepared.MediaHash {
				t.Fatal("media not pinned")
			}
		}
		data, _ := json.Marshal(completeCall())
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
	})
	if _, err = c.Submit(t.Context(), execOrg, r.Request, media); err != nil {
		t.Fatal(err)
	}
	if _, err = c.Lookup(t.Context(), execOrg, r.Request.OperationID); err != nil {
		t.Fatal(err)
	}
	if _, err = c.Poll(t.Context(), execOrg, execCall); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatal("unexpected network operations")
	}
	if _, err = c.Poll(t.Context(), execOrg, "../../other"); !errors.Is(err, ErrInvalid) || n != 3 {
		t.Fatal("path injection allowed")
	}
}
func TestGoogleChannelNetworkErrorsNeverRetryAndKnownRejectionIsDistinct(t *testing.T) {
	r, media, _ := executorFixture(t)
	for _, scenario := range []struct {
		name         string
		status       int
		body         string
		transportErr bool
		want         error
	}{
		{"lost", 0, "", true, ErrUnavailable},
		{"rejected", 503, `{"schema_version":1,"state":"rejected","accepted":false}`, false, ErrRejected},
		{"ambiguous", 503, `{"error":"unavailable"}`, false, ErrUnavailable},
		{"duplicate", 503, `{"schema_version":1,"state":"rejected","accepted":true,"accepted":false}`, false, ErrUnavailable},
		{"redirect", 307, `{}`, false, ErrUnavailable},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			c, _ := NewGoogleChannel("https://channel.internal", strings.Repeat("x", 32), "")
			n := 0
			c.http.Transport = analysisTransport(func(*http.Request) (*http.Response, error) {
				n++
				if scenario.transportErr {
					return nil, errors.New("private credential must not escape")
				}
				return &http.Response{StatusCode: scenario.status, Body: io.NopCloser(strings.NewReader(scenario.body))}, nil
			})
			_, err := c.Submit(context.Background(), execOrg, r.Request, media)
			if !errors.Is(err, scenario.want) || n != 1 {
				t.Fatal("unsafe retry/error", err, n)
			}
		})
	}
}
func TestGoogleChannelRejectsUntrustedOrigins(t *testing.T) {
	for _, origin := range []string{"http://remote.internal", "https://user:password@remote.internal", "https://remote.internal/path", "https://remote.internal?x=1", "https://remote.internal#fragment"} {
		if _, err := NewGoogleChannel(origin, strings.Repeat("x", 32), ""); err == nil {
			t.Fatal("untrusted origin accepted")
		}
	}
}

func TestGoogleAnalysisCapabilitiesUsesLiveVerifiedModels(t *testing.T) {
	for _, scenario := range []string{"enabled", "disabled", "duplicate-model", "unknown-version", "wrong-channel", "missing-schema", "duplicate-json", "unsafe-model", "unavailable"} {
		t.Run(scenario, func(t *testing.T) {
			c, _ := NewGoogleChannel("https://channel.internal", strings.Repeat("x", 32), "")
			v := Capabilities{SchemaVersion: 1, ChannelID: "google", Capability: "analysis", State: "enabled", Models: []string{"gemini-3.1-pro-preview"}, MIME: []string{"video/mp4", "audio/wav"}, MaxMediaBytes: MaxMediaBytes, SourceText: true, VideoRange: true, ResponseSchema: true}
			switch scenario {
			case "disabled":
				v.State = "disabled"
				v.Models = []string{}
			case "duplicate-model":
				v.Models = append(v.Models, v.Models[0])
			case "unknown-version":
				v.SchemaVersion = 2
			case "wrong-channel":
				v.ChannelID = "other"
			case "missing-schema":
				v.ResponseSchema = false
			case "unsafe-model":
				v.Models = []string{"bad/model"}
			}
			raw, _ := json.Marshal(v)
			if scenario == "duplicate-json" {
				raw = append([]byte(`{"execution_state":"disabled",`), raw[1:]...)
			}
			n := 0
			c.http.Transport = analysisTransport(func(r *http.Request) (*http.Response, error) {
				n++
				if r.Method != "GET" || r.URL.Path != "/v1/analysis/capabilities" || r.Header.Get("X-Organization-Id") != execOrg {
					t.Fatal("unscoped discovery")
				}
				status := 200
				if scenario == "unavailable" {
					status = 503
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
			})
			got, err := c.Capabilities(t.Context(), execOrg)
			if scenario == "enabled" || scenario == "disabled" {
				if err != nil || got.State != scenario {
					t.Fatal("valid discovery rejected", err)
				}
			} else if !errors.Is(err, ErrUnavailable) {
				t.Fatal("unsafe discovery accepted", err)
			}
			if n != 1 {
				t.Fatal("discovery retried")
			}
		})
	}
}

func TestObservationQuoteOnlySendsModelAndStepCount(t *testing.T) {
	c, err := NewGoogleChannel("https://channel.internal", strings.Repeat("x", 32), "")
	if err != nil {
		t.Fatal(err)
	}
	source := Source{DurationMS: 61000, HasAudio: true, SHA256: strings.Repeat("a", 64)}
	calls := 0
	const active = `{"source":"google","models":[{"model_id":"gemini","operation":"world.analyze","unit":"USD"}]}`
	catalog := active
	const prefix = `{"source":"google","model_id":"gemini","operation":"world.analyze","unit":"USD","count":4,`
	reply := prefix + `"status":"unknown","amount":null,"reason":"rate_unknown"}`
	c.http.Transport = analysisTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Path != "/v1/budget" || req.Method != "POST" || req.Header.Get("X-Caller-Id") != "world-analysis" || req.Header.Get("X-Organization-Id") != execOrg {
			t.Fatal("unexpected request")
		}
		var body map[string]any
		if json.NewDecoder(req.Body).Decode(&body) != nil {
			t.Fatal("bad body")
		}
		if body["action"] == "list" {
			if len(body) != 2 || body["operation"] != "world.analyze" {
				t.Fatal("unexpected catalog parameters")
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(catalog))}, nil
		}
		if len(body) != 5 || body["count"] != float64(4) || body["action"] != "quote" || body["operation"] != "world.analyze" || body["model_id"] != "gemini" {
			t.Fatal("unexpected quote parameters")
		}
		if spec, ok := body["spec"].(map[string]any); !ok || len(spec) != 0 {
			t.Fatal("unexpected analysis inputs")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(reply))}, nil
	})
	q, err := c.QuoteObservations(t.Context(), execOrg, "gemini", source)
	if err != nil || q.AmountUSD != nil || q.Visual != 2 || q.Audio != 2 || q.Reason != "rate_unknown" {
		t.Fatal(q, err)
	}
	reply = prefix + `"status":"estimated","amount":"0","reason":null}`
	q, err = c.QuoteObservations(t.Context(), execOrg, "gemini", source)
	if err != nil || q.AmountUSD == nil || *q.AmountUSD != "0" {
		t.Fatal(q, err)
	}
	valid := reply
	for _, field := range []string{"google", "gemini", "world.analyze", "USD", "estimated", `"count":4`} {
		reply = strings.Replace(valid, field, field+"0", 1)
		if _, err = c.QuoteObservations(t.Context(), execOrg, "gemini", source); !errors.Is(err, ErrUnavailable) {
			t.Fatal(field, err)
		}
	}
	if calls != 16 {
		t.Fatal(calls)
	}
	for _, field := range []string{"google", "world.analyze", "USD"} {
		catalog = strings.Replace(active, field, field+"0", 1)
		if _, err = c.QuoteObservations(t.Context(), execOrg, "gemini", source); !errors.Is(err, ErrUnavailable) {
			t.Fatal(field, err)
		}
	}
	catalog = `{"source":"google","models":[]}`
	q, err = c.QuoteObservations(t.Context(), execOrg, "gemini", source)
	if err != nil || q.AmountUSD != nil || q.Reason != "estimate_unavailable" || calls != 20 {
		t.Fatal(q, err, calls)
	}
	source.DurationMS = 900000
	q, err = c.QuoteObservations(t.Context(), execOrg, "gemini", source)
	if err != nil || q.AmountUSD != nil || q.Visual != 20 || q.Audio != 15 || calls != 20 {
		t.Fatal(q, err, calls)
	}
}

func TestObservationQuoteExactFields(t *testing.T) {
	c, err := NewGoogleChannel("https://channel.internal", strings.Repeat("x", 32), "")
	if err != nil {
		t.Fatal(err)
	}
	source := Source{DurationMS: 61000, HasAudio: true, SHA256: strings.Repeat("a", 64)}
	const catalog = `{"source":"google","models":[{"model_id":"gemini","operation":"world.analyze","unit":"USD"}]}`
	const quote = `{"source":"google","model_id":"gemini","operation":"world.analyze","unit":"USD","count":4,"status":"estimated","amount":"8","reason":null}`
	for _, tc := range []struct {
		name, list, result string
		calls              int
	}{
		{"catalog balance", strings.Replace(catalog, "{", `{"balance":9,`, 1), quote, 1},
		{"model alias", strings.Replace(catalog, `"model_id":`, `"MODEL_ID":"other","model_id":`, 1), quote, 1},
		{"amount alias", catalog, strings.Replace(quote, `"reason":`, `"Amount":"0","reason":`, 1), 2},
		{"wrong case", catalog, strings.Replace(quote, "amount", "Amount", 1), 2},
		{"platform points", catalog, strings.Replace(quote, "{", `{"points":0,`, 1), 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			c.http.Transport = analysisTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.URL.Path != "/v1/budget" || calls > tc.calls {
					t.Fatal("unexpected request")
				}
				body := tc.list
				if calls == 2 {
					body = tc.result
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			q, err := c.QuoteObservations(t.Context(), execOrg, "gemini", source)
			if !errors.Is(err, ErrUnavailable) || q.AmountUSD != nil || calls != tc.calls {
				t.Fatal(q, err, calls)
			}
		})
	}
}

func TestAnalysisSubmissionsDoNotForwardHistoricalLimits(t *testing.T) {
	_, _, a, p, r := learningFixture(t)
	c, err := NewGoogleChannel("https://channel.internal", strings.Repeat("x", 32), "")
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	c.http.Transport = analysisTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		var body map[string]any
		if req.URL.Path != "/v1/calls" || json.NewDecoder(req.Body).Decode(&body) != nil {
			t.Fatal("unexpected request")
		}
		for _, key := range []string{"budget_limit", "total_budget", "budget_per_call", "price_ceiling"} {
			if _, present := body[key]; present {
				t.Fatal(key)
			}
		}
		data, _ := json.Marshal(completeCall())
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
	})
	if _, err = c.SubmitAssociation(t.Context(), execOrg, a.Request); err != nil {
		t.Fatal(err)
	}
	if _, err = c.SubmitPrompts(t.Context(), execOrg, p[0].Request); err != nil {
		t.Fatal(err)
	}
	if _, err = c.SubmitResults(t.Context(), execOrg, r[0].Request); err != nil {
		t.Fatal(err)
	}
	if calls != 3 {
		t.Fatal(calls)
	}
}

func TestObservationQuoteDenialStopsAtFailedPhase(t *testing.T) {
	c, err := NewGoogleChannel("https://channel.internal", strings.Repeat("x", 32), "")
	if err != nil {
		t.Fatal(err)
	}
	src := Source{DurationMS: 61000, HasAudio: true, SHA256: strings.Repeat("a", 64)}
	for _, status := range []int{401, 403, 503} {
		for _, phase := range []int{1, 2} {
			calls := 0
			c.http.Transport = analysisTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.URL.Path != "/v1/budget" || calls > phase {
					t.Fatal("unexpected channel request")
				}
				if calls == phase {
					return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("private"))}, nil
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"source":"google","models":[{"model_id":"gemini","operation":"world.analyze","unit":"USD"}]}`))}, nil
			})
			_, err := c.QuoteObservations(t.Context(), execOrg, "gemini", src)
			want := ErrQuoteForbidden
			if status == 503 {
				want = ErrUnavailable
			}
			if !errors.Is(err, want) || calls != phase {
				t.Fatalf("status %d phase %d calls %d error %v", status, phase, calls, err)
			}
		}
	}
}
