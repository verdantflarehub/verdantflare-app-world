package main

import (
	"os"

	"github.com/verdantflarehub/verdantflare-app-world/internal/operatorcontrol"
)

func newWorldMirrorServer() *operatorcontrol.Server {
	spec := operatorcontrol.WorldMirrorSpec()
	if envID := os.Getenv("VF_APP_ID"); envID != "" {
		spec.AppID = envID
	}
	srv := operatorcontrol.NewServer(spec)
	srv.Runtime = operatorcontrol.NewDefaultRuntimeForwarder(spec.AppID)
	return srv
}

func main() {
	operatorcontrol.RunMain(newWorldMirrorServer())
}
