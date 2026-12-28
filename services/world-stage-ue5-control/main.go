// Command world-stage-ue5-control is the CPU-only authorized control proxy for
// the L1 live-stage runtime. It is the legal :5056 GPU holder for the
// world-stage-ue5 Deployment and forwards operator-engine warm/reclaim/status
// with the projected verdantflare-operator-engine ServiceAccount token, so
// world-mcp-server never forges a holder identity.
package main

import (
	"context"
	"net/url"
	"os"
	"strings"

	"github.com/verdantflarehub/verdantflare-app-world/internal/operatorcontrol"
)

type workloadScopedForwarder struct {
	inner    operatorcontrol.RuntimeForwarder
	workload string
}

func (w workloadScopedForwarder) Forward(ctx context.Context, method, subPath string, body []byte) (int, []byte, error) {
	base, query, hasQ := strings.Cut(strings.TrimLeft(subPath, "/"), "?")
	if w.workload != "" && (base == "warm" || base == "reclaim" || base == "status" || base == "logs" || base == "events") {
		vals, _ := url.ParseQuery(query)
		if vals.Get("workload") == "" {
			if hasQ && query != "" {
				subPath = base + "?" + query + "&workload=" + url.QueryEscape(w.workload)
			} else {
				subPath = base + "?workload=" + url.QueryEscape(w.workload)
			}
		}
	}
	return w.inner.Forward(ctx, method, subPath, body)
}

func newWorldStageUE5Server(getenv func(string) string) *operatorcontrol.Server {
	spec := operatorcontrol.WorldStageUE5Spec()
	if envID := getenv("VF_APP_ID"); envID != "" {
		spec.AppID = envID
	}
	srv := operatorcontrol.NewServer(spec)
	srv.Runtime = workloadScopedForwarder{
		inner:    operatorcontrol.NewDefaultRuntimeForwarder(spec.AppID),
		workload: operatorcontrol.StageWorkload(spec.AppID),
	}
	srv.LeaseProxy = operatorcontrol.NewLeaseProxyFromEnv(spec.AppID, getenv)
	return srv
}

func main() {
	operatorcontrol.RunMain(newWorldStageUE5Server(os.Getenv))
}
