// Command world-stage-ue5-control is the CPU-only authorized control proxy for
// the L1 live-stage runtime. It is the legal :5056 GPU holder for the
// world-stage-ue5 Deployment and forwards operator-engine warm/reclaim/status
// with the projected verdantflare-operator-engine ServiceAccount token, so
// world-mcp-server never forges a holder identity.
package main

import (
	"os"

	"github.com/verdantflarehub/verdantflare-app-world/internal/operatorcontrol"
)

func newWorldStageUE5Server(getenv func(string) string) *operatorcontrol.Server {
	spec := operatorcontrol.WorldStageUE5Spec()
	if envID := getenv("VF_APP_ID"); envID != "" {
		spec.AppID = envID
	}
	srv := operatorcontrol.NewServer(spec)
	srv.Runtime = operatorcontrol.NewDefaultRuntimeForwarder(spec.AppID)
	srv.LeaseProxy = operatorcontrol.NewLeaseProxyFromEnv(spec.AppID, getenv)
	return srv
}

func main() {
	operatorcontrol.RunMain(newWorldStageUE5Server(os.Getenv))
}
