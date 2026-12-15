package main

import (
	"testing"
	"time"
)

func TestStageTopLightsPrefersKeyTopElseDirectional(t *testing.T) {
	bistro := map[string]StageLightState{"key_top": {Kind: "directional"}, "fill_cool": {Kind: "spot"}, "awning_globe_01": {Kind: "point"}}
	if got := stageTopLights(bistro); len(got) != 1 || !got["key_top"] {
		t.Fatalf("bistro top light: %v", got)
	}
	other := map[string]StageLightState{"sun": {Kind: "directional"}, "fill": {Kind: "spot"}}
	if got := stageTopLights(other); len(got) != 1 || !got["sun"] {
		t.Fatalf("directional fallback: %v", got)
	}
}

func TestEnhancerViewOmitsRuntimeVersionWhenNGXUnavailable(t *testing.T) {
	_, caps := enhancerViews(EnhancerState{Capabilities: EnhancerCapabilities{Available: false, RuntimeVersion: "310.9.16.0", UnavailableReason: "host_ngx_not_mounted"}}, time.Now())
	if caps.Enhancer.RuntimeVersion != "" || caps.Enhancer.ActiveTransport != "e0" {
		t.Fatalf("unavailable NGX must not report a runtime version: %+v", caps.Enhancer)
	}
	_, caps = enhancerViews(EnhancerState{Capabilities: EnhancerCapabilities{Available: true, ActiveTransport: "e1", SupportedTransports: []string{"e0", "e1"}}}, time.Now())
	if caps.Enhancer.RuntimeVersion != StageNGXRuntime {
		t.Fatalf("available NGX keeps the runtime version: %+v", caps.Enhancer)
	}
}

func TestStageOpenWaitStaysUnderGatewayBudget(t *testing.T) {
	if defaultStageOpenWait >= 60*time.Second {
		t.Fatalf("stage open wait %s must stay below the 60 s Studio gateway budget", defaultStageOpenWait)
	}
}
