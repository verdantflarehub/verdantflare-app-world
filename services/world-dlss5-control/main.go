package main

import (
	"os"

	"github.com/verdantflarehub/verdantflare-app-world/internal/operatorcontrol"
)

func newWorldDLSS5Server() *operatorcontrol.Server {
	spec := operatorcontrol.WorldDLSS5Spec()
	if envID := os.Getenv("VF_APP_ID"); envID != "" {
		spec.AppID = envID
	}
	srv := operatorcontrol.NewServer(spec)
	srv.Runtime = operatorcontrol.NewDefaultRuntimeForwarder(spec.AppID)
	return srv
}

func main() {
	operatorcontrol.RunMain(newWorldDLSS5Server())
}
