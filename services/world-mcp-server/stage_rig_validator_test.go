package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func mutateRig(t *testing.T, fn func(map[string]any)) (MapPackageSource, []byte) {
	t.Helper()
	glb := makeGLB(t, "WetAsphalt", "MudDecal", "Glass")
	doc := validRigDoc(glb)
	fn(doc)
	src := packageFor(t, doc, glb)
	return src, src.Files["rig/stage_rig.json"]
}

func TestStageRigAcceptsValidPackage(t *testing.T) {
	src, raw := mutateRig(t, func(map[string]any) {})
	rig, err := ValidateStageRig(raw, src)
	if err != nil {
		t.Fatal("valid rig rejected:", err)
	}
	if len(rig.Lights) != 3 || len(rig.Cameras) != 2 || len(rig.MaterialOverrides) != 2 || len(rig.RigSHA256) != 64 {
		t.Fatalf("unexpected rig %+v", rig)
	}
	if rig.Lights[2].Enabled == nil || *rig.Lights[2].Enabled {
		t.Fatal("enabled flag lost")
	}
}

func TestStageRigRejectsWithExactFieldPath(t *testing.T) {
	light := func(doc map[string]any, i int) map[string]any { return doc["lights"].([]any)[i].(map[string]any) }
	cases := []struct {
		name  string
		mut   func(map[string]any)
		field string
	}{
		{"schema version", func(d map[string]any) { d["schema_version"] = "stage-rig/v2" }, "schema_version"},
		{"unknown root field", func(d map[string]any) { d["fallback_material"] = "default" }, "fallback_material"},
		{"missing scene sha", func(d map[string]any) {
			delete(d["backdrop"].(map[string]any)["scene_glb"].(map[string]any), "sha256")
		}, "backdrop.scene_glb.sha256"},
		{"uppercase sha", func(d map[string]any) {
			g := d["backdrop"].(map[string]any)["scene_glb"].(map[string]any)
			g["sha256"] = strings.ToUpper(g["sha256"].(string))
		}, "backdrop.scene_glb.sha256"},
		{"well-formed sha but wrong content", func(d map[string]any) {
			d["backdrop"].(map[string]any)["scene_glb"].(map[string]any)["sha256"] = strings.Repeat("0", 64)
		}, "backdrop.scene_glb.sha256"},
		{"dotdot traversal", func(d map[string]any) {
			d["backdrop"].(map[string]any)["scene_glb"].(map[string]any)["path"] = "backdrop/../../etc/scene.glb"
		}, "backdrop.scene_glb.path"},
		{"encoded traversal", func(d map[string]any) {
			d["backdrop"].(map[string]any)["scene_glb"].(map[string]any)["path"] = "backdrop/%2e%2e/scene.glb"
		}, "backdrop.scene_glb.path"},
		{"absolute path", func(d map[string]any) {
			d["backdrop"].(map[string]any)["scene_glb"].(map[string]any)["path"] = "/etc/scene.glb"
		}, "backdrop.scene_glb.path"},
		{"windows path", func(d map[string]any) {
			d["backdrop"].(map[string]any)["scene_glb"].(map[string]any)["path"] = "C:\\scene.glb"
		}, "backdrop.scene_glb.path"},
		{"nul byte", func(d map[string]any) {
			d["backdrop"].(map[string]any)["scene_glb"].(map[string]any)["path"] = "backdrop/scene\x00.glb"
		}, "backdrop.scene_glb.path"},
		{"ev100 too high", func(d map[string]any) { d["color_pipeline"].(map[string]any)["manual_ev100"] = 16.5 }, "color_pipeline.manual_ev100"},
		{"ev100 too low", func(d map[string]any) { d["color_pipeline"].(map[string]any)["manual_ev100"] = -6.01 }, "color_pipeline.manual_ev100"},
		{"auto exposure", func(d map[string]any) { d["color_pipeline"].(map[string]any)["auto_exposure"] = true }, "color_pipeline.auto_exposure"},
		{"view transform", func(d map[string]any) { d["color_pipeline"].(map[string]any)["view_transform"] = "Filmic" }, "color_pipeline.view_transform"},
		{"kelvin low", func(d map[string]any) { light(d, 1)["kelvin"] = 1799 }, "lights[1].kelvin"},
		{"kelvin high", func(d map[string]any) { light(d, 1)["kelvin"] = 12001 }, "lights[1].kelvin"},
		{"negative photometry", func(d map[string]any) { light(d, 1)["luminous_intensity_cd"] = -1 }, "lights[1].luminous_intensity_cd"},
		{"lux on point light", func(d map[string]any) {
			delete(light(d, 1), "luminous_intensity_cd")
			light(d, 1)["illuminance_lux"] = 5
		}, "lights[1].illuminance_lux"},
		{"two photometric units", func(d map[string]any) { light(d, 1)["luminous_flux_lm"] = 10 }, "lights[1]"},
		{"tint out of range", func(d map[string]any) { light(d, 0)["tint_rgb"] = []any{1.2, 1, 1} }, "lights[0].tint_rgb[0]"},
		{"non unit quaternion", func(d map[string]any) { light(d, 0)["rotation_xyzw"] = []any{0, 0, 0, 2} }, "lights[0].rotation_xyzw"},
		{"duplicate light", func(d map[string]any) { light(d, 1)["light_id"] = "sun" }, "lights[1].light_id"},
		{"unknown kind", func(d map[string]any) { light(d, 1)["kind"] = "area" }, "lights[1].kind"},
		{"sensor zero", func(d map[string]any) {
			d["cameras"].([]any)[0].(map[string]any)["sensor_width_mm"] = 0
		}, "cameras[0].sensor_width_mm"},
		{"focal negative", func(d map[string]any) {
			d["cameras"].([]any)[1].(map[string]any)["focal_length_mm"] = -35
		}, "cameras[1].focal_length_mm"},
		{"sensor fit", func(d map[string]any) { d["cameras"].([]any)[0].(map[string]any)["sensor_fit"] = "VERTICAL" }, "cameras[0].sensor_fit"},
		{"clip order", func(d map[string]any) { d["cameras"].([]any)[0].(map[string]any)["clip_far_m"] = 0.05 }, "cameras[0].clip_far_m"},
		{"unknown material role", func(d map[string]any) {
			d["material_overrides"].([]any)[1].(map[string]any)["material_role"] = "custom_hair_shader"
		}, "material_overrides[1].material_role"},
		{"material slot missing", func(d map[string]any) {
			d["material_overrides"].([]any)[0].(map[string]any)["material_name"] = "NotInGLB"
		}, "material_overrides[0].material_name"},
		{"spz without skyline", func(d map[string]any) {
			d["backdrop"].(map[string]any)["scene_spz"] = map[string]any{"path": "backdrop/scene.spz", "sha256": strings.Repeat("a", 64)}
		}, "backdrop.skyline_min_radius_m"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src, raw := mutateRig(t, tc.mut)
			_, err := ValidateStageRig(raw, src)
			if err == nil {
				t.Fatal("invalid rig accepted")
			}
			if err.FieldPath != tc.field {
				t.Fatalf("field path %q, want %q (%s)", err.FieldPath, tc.field, err.Reason)
			}
			se := err.StageError()
			if se.HTTPStatus != 422 || se.Code != "INVALID_STAGE_RIG" {
				t.Fatal("wrong envelope", se)
			}
		})
	}
}

func TestStageRigRejectsNonFiniteNumbers(t *testing.T) {
	glb := makeGLB(t, "WetAsphalt", "MudDecal")
	doc := validRigDoc(glb)
	raw, _ := json.Marshal(doc)
	src := packageFor(t, doc, glb)
	for _, bad := range []string{`9.5`} {
		for _, repl := range []string{`NaN`, `Infinity`, `-Infinity`, `1e999`, `"9.5"`} {
			mutated := strings.Replace(string(raw), `"manual_ev100":`+bad, `"manual_ev100":`+repl, 1)
			if mutated == string(raw) {
				t.Fatal("fixture did not contain manual_ev100")
			}
			_, err := ValidateStageRig([]byte(mutated), src)
			if err == nil {
				t.Fatalf("non-finite %s accepted", repl)
			}
			if err.FieldPath != "color_pipeline.manual_ev100" && err.FieldPath != "$" {
				t.Fatalf("unexpected field %q for %s", err.FieldPath, repl)
			}
		}
	}
	if _, err := ValidateStageRig(append(raw, []byte(` {}`)...), src); err == nil || err.FieldPath != "$" {
		t.Fatal("trailing document accepted")
	}
}

func TestStageRigRejectsSymlinksInMemoryAndOnDisk(t *testing.T) {
	src, raw := mutateRig(t, func(map[string]any) {})
	src.Symlinks["backdrop"] = true
	if _, err := ValidateStageRig(raw, src); err == nil || err.FieldPath != "backdrop.scene_glb.path" {
		t.Fatal("symlinked directory accepted", err)
	}
	dir := t.TempDir()
	glb := makeGLB(t, "WetAsphalt", "MudDecal")
	doc := validRigDoc(glb)
	rigRaw, _ := json.Marshal(doc)
	_ = os.MkdirAll(filepath.Join(dir, "rig"), 0o755)
	_ = os.MkdirAll(filepath.Join(dir, "real"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "rig", "stage_rig.json"), rigRaw, 0o644)
	_ = os.WriteFile(filepath.Join(dir, "real", "scene.glb"), glb, 0o644)
	if runtime.GOOS == "windows" {
		_ = os.MkdirAll(filepath.Join(dir, "backdrop"), 0o755)
		_ = os.WriteFile(filepath.Join(dir, "backdrop", "scene.glb"), glb, 0o644)
		if _, err := ValidateStageRigPackage(DirPackageSource{Root: dir}, "rig/stage_rig.json"); err != nil {
			t.Fatal("regular on-disk package rejected:", err)
		}
		return
	}
	if err := os.Symlink(filepath.Join(dir, "real"), filepath.Join(dir, "backdrop")); err != nil {
		t.Skip("symlink unsupported:", err)
	}
	_, err := ValidateStageRigPackage(DirPackageSource{Root: dir}, "rig/stage_rig.json")
	if err == nil || err.FieldPath != "backdrop.scene_glb.path" || !strings.Contains(err.Reason, "symlink") {
		t.Fatal("on-disk symlink accepted:", err)
	}
}

func TestStageRigRejectsNonGLBContainer(t *testing.T) {
	glb := []byte("not a glb at all, just bytes......")
	doc := validRigDoc(glb)
	delete(doc, "material_overrides")
	src := packageFor(t, doc, glb)
	_, err := ValidateStageRig(src.Files["rig/stage_rig.json"], src)
	if err == nil || err.FieldPath != "backdrop.scene_glb.path" {
		t.Fatal("non-glb accepted", err)
	}
}

func TestOptionalIndoorRig(t *testing.T) {
	configure := func(d map[string]any) {
		d["environment"] = map[string]any{"intensity": 0.32, "color": []any{1, 1, 1}, "background_srgb8": []any{154, 154, 154}}
		d["color_pipeline"].(map[string]any)["white_temp_k"] = 5000
		l := d["lights"].([]any)[1].(map[string]any)
		l["kind"] = "rect"
		l["width_m"] = 1.5
		l["height_m"] = 2.0
	}
	src, raw := mutateRig(t, configure)
	rig, e := ValidateStageRig(raw, src)
	if e != nil {
		t.Fatal(e)
	}
	if rig.Environment.Background[0] != 154 || *rig.ColorPipeline.WhiteTempK != 5000 || *rig.Lights[1].WidthM != 1.5 {
		t.Fatal("lost optional rig fields")
	}
	for _, bad := range []func(map[string]any){
		func(d map[string]any) { d["environment"].(map[string]any)["background_srgb8"] = []any{1, 2, 3.1} },
		func(d map[string]any) { d["color_pipeline"].(map[string]any)["white_temp_k"] = 0 },
		func(d map[string]any) { delete(d["lights"].([]any)[1].(map[string]any), "height_m") },
		func(d map[string]any) { d["lights"].([]any)[1].(map[string]any)["source_radius_m"] = .1 },
	} {
		src, raw := mutateRig(t, func(d map[string]any) { configure(d); bad(d) })
		if _, e := ValidateStageRig(raw, src); e == nil {
			t.Fatal("invalid optional field accepted")
		}
	}
}
