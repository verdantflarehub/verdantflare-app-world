package main

import (
	"os"

	"github.com/verdantflarehub/verdantflare-app-world/internal/operatorcontrol"
)

func newWorld3DGSServer() *operatorcontrol.Server {
	spec := operatorcontrol.World3DGSSpec()
	if envID := os.Getenv("VF_APP_ID"); envID != "" {
		spec.AppID = envID
	}
	srv := operatorcontrol.NewServer(spec)
	srv.Runtime = operatorcontrol.NewDefaultRuntimeForwarder(spec.AppID)
	srv.LeaseProxy = operatorcontrol.NewLeaseProxyFromEnv(spec.AppID, os.Getenv)
	return srv
}

func main() {
	operatorcontrol.RunMain(newWorld3DGSServer())
}
