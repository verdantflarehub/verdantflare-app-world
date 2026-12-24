package main

import "testing"

func TestStageDebugRig(t *testing.T) {
	for _, v := range []struct {
		enabled bool
		view    string
		valid   bool
	}{
		{true, "surface", true}, {false, "surface", false}, {true, "r.ScreenPercentage 50", false},
		{true, "hit", true}, {true, "white_off", true}, {true, "agx", true},
	} {
		src, raw := mutateRig(t, func(doc map[string]any) {
			doc["debug_session"] = v.enabled
			doc["debug_views"] = map[string]any{"cam_a": v.view}
			doc["room_rects_xz"] = [][]float64{{0, 0, 2, 2}}
			doc["agx_mhc"] = true
		})
		rig, err := ValidateStageRig(raw, src)
		if (err == nil) != v.valid {
			t.Fatalf("%+v: %v", v, err)
		}
		if v.valid && (rig.DebugViews["cam_a"] != v.view || len(rig.RoomRectsXZ) != 1 || !rig.AgxMHC) {
			t.Fatal("missing stage options")
		}
	}
}
