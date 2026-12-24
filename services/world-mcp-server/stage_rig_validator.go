package main

// Stage Rig v1 fail-closed static validator (design 搂3.1, acceptance S1).
//
// Every rejection is a structured 422 INVALID_STAGE_RIG carrying the exact
// field path. Validation runs strictly before any :5056 lease request or Cook
// trigger; callers must not reach the scheduler when this returns an error.

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	StageRigSchemaVersion = "stage-rig/v1"
	maxStageRigBytes      = 1 << 20
	maxSceneGLBBytes      = 4 << 30
	maxSceneSPZBytes      = 128 << 20
	maxRigLights          = 256
	maxRigCameras         = 256
	maxRigMaterials       = 4096
)

// StageMaterialRoles is the closed five-role whitelist shared by UE5 and Cycles.
var StageMaterialRoles = map[string]bool{
	"standard_pbr":             true,
	"wet_clearcoat_normal":     true,
	"dithered_decal_blend":     true,
	"subsurface_opal_lamp":     true,
	"architectural_thin_glass": true,
}

var (
	stageIDPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	sha256LowerPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// StageRigError is the structured INVALID_STAGE_RIG rejection.
type StageRigError struct {
	FieldPath string `json:"field_path"`
	Reason    string `json:"reason"`
}

func (e *StageRigError) Error() string {
	return "INVALID_STAGE_RIG: " + e.FieldPath + ": " + e.Reason
}

// StageError converts the rig rejection into the control-plane error envelope.
func (e *StageRigError) StageError() *StageError {
	return &StageError{HTTPStatus: http.StatusUnprocessableEntity, Code: "INVALID_STAGE_RIG", Message: e.Reason, FieldPath: e.FieldPath}
}

func rigErr(field, format string, args ...any) *StageRigError {
	return &StageRigError{FieldPath: field, Reason: fmt.Sprintf(format, args...)}
}

// StagePackageSource abstracts the set package filesystem so that path safety
// (no traversal, no symlink) is checked against the real backing store.
type StagePackageSource interface {
	// Lstat reports whether rel exists and whether any component is a symlink.
	Lstat(rel string) (size int64, symlink bool, err error)
	Open(rel string) (io.ReadCloser, error)
}

// DirPackageSource serves a set package rooted at an on-disk directory and
// refuses to follow any symlink at any path component.
type DirPackageSource struct{ Root string }

func (d DirPackageSource) Lstat(rel string) (int64, bool, error) {
	cur := filepath.Clean(d.Root)
	for _, part := range strings.Split(rel, "/") {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			return 0, false, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return 0, true, nil
		}
	}
	info, err := os.Lstat(cur)
	if err != nil {
		return 0, false, err
	}
	if !info.Mode().IsRegular() {
		return 0, false, errors.New("not a regular file")
	}
	return info.Size(), false, nil
}

func (d DirPackageSource) Open(rel string) (io.ReadCloser, error) {
	if _, symlink, err := d.Lstat(rel); err != nil || symlink {
		return nil, errors.New("unsafe package path")
	}
	return os.Open(filepath.Join(filepath.Clean(d.Root), filepath.FromSlash(rel)))
}

// MapPackageSource is an in-memory package (Artifact-downloaded bytes).
type MapPackageSource struct {
	Files    map[string][]byte
	Symlinks map[string]bool
}

func (m MapPackageSource) Lstat(rel string) (int64, bool, error) {
	parts := strings.Split(rel, "/")
	for i := range parts {
		if m.Symlinks[strings.Join(parts[:i+1], "/")] {
			return 0, true, nil
		}
	}
	b, ok := m.Files[rel]
	if !ok {
		return 0, false, fs.ErrNotExist
	}
	return int64(len(b)), false, nil
}

func (m MapPackageSource) Open(rel string) (io.ReadCloser, error) {
	if _, symlink, err := m.Lstat(rel); err != nil || symlink {
		return nil, errors.New("unsafe package path")
	}
	return io.NopCloser(bytes.NewReader(m.Files[rel])), nil
}

// StageRig is the validated, typed rig.
type StageEnvironment struct {
	Intensity  float64    `json:"intensity"`
	Color      [3]float64 `json:"color"`
	Background [3]uint8   `json:"background_srgb8"`
}

type StageRig struct {
	DebugSession         bool                  `json:"debug_session,omitempty"`
	DebugViews           map[string]string     `json:"debug_views,omitempty"`
	RoomRectsXZ          [][4]float64          `json:"room_rects_xz,omitempty"`
	AgxMHC               bool                  `json:"agx_mhc,omitempty"`
	CompensateBackground bool                  `json:"compensate_background,omitempty"`
	Environment          *StageEnvironment     `json:"environment,omitempty"`
	SchemaVersion        string                `json:"schema_version"`
	Backdrop             StageRigBackdrop      `json:"backdrop"`
	ColorPipeline        StageRigColor         `json:"color_pipeline"`
	Lights               []StageRigLight       `json:"lights"`
	Cameras              []StageRigCamera      `json:"cameras"`
	MaterialOverrides    []StageRigMaterialRef `json:"material_overrides"`
	RigSHA256            string                `json:"-"`
	SceneMaterials       []string              `json:"-"`
}

type StageRigFileRef struct {
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
}

type StageRigBackdrop struct {
	SceneGLB          StageRigFileRef  `json:"scene_glb"`
	SceneSPZ          *StageRigFileRef `json:"scene_spz,omitempty"`
	SkylineMinRadiusM *float64         `json:"skyline_min_radius_m,omitempty"`
}

type StageRigColor struct {
	WhiteTempK    *float64 `json:"white_temp_k,omitempty"`
	WorkingSpace  string   `json:"working_space"`
	ViewTransform string   `json:"view_transform"`
	ManualEV100   float64  `json:"manual_ev100"`
}

type StageRigLight struct {
	VisibleGlossy                 *bool      `json:"visible_glossy,omitempty"`
	WidthM                        *float64   `json:"width_m,omitempty"`
	HeightM                       *float64   `json:"height_m,omitempty"`
	SourceRadiusM                 *float64   `json:"source_radius_m,omitempty"`
	LightID                       string     `json:"light_id"`
	Kind                          string     `json:"kind"`
	PositionM                     [3]float64 `json:"position_m"`
	RotationXYZW                  [4]float64 `json:"rotation_xyzw"`
	IlluminanceLux                *float64   `json:"illuminance_lux,omitempty"`
	LuminousIntensityCd           *float64   `json:"luminous_intensity_cd,omitempty"`
	LuminousFluxLm                *float64   `json:"luminous_flux_lm,omitempty"`
	Kelvin                        float64    `json:"kelvin"`
	TintRGB                       [3]float64 `json:"tint_rgb"`
	CastShadows                   bool       `json:"cast_shadows"`
	VolumetricScatteringIntensity float64    `json:"volumetric_scattering_intensity"`
	FixtureNodeName               string     `json:"fixture_node_name,omitempty"`
	Enabled                       *bool      `json:"enabled,omitempty"`
}

type StageRigCamera struct {
	CameraID       string     `json:"camera_id"`
	PositionM      [3]float64 `json:"position_m"`
	RotationXYZW   [4]float64 `json:"rotation_xyzw"`
	SensorWidthMM  float64    `json:"sensor_width_mm"`
	SensorHeightMM float64    `json:"sensor_height_mm"`
	FocalLengthMM  float64    `json:"focal_length_mm"`
	SensorFit      string     `json:"sensor_fit"`
	ClipNearM      float64    `json:"clip_near_m"`
	ClipFarM       float64    `json:"clip_far_m"`
}

type StageRigMaterialRef struct {
	MaterialName string `json:"material_name"`
	MaterialRole string `json:"material_role"`
}

// ValidateStageRigPackage loads rigPath from src and validates the rig and all
// referenced files. It never touches the network or the GPU scheduler.
func ValidateStageRigPackage(src StagePackageSource, rigPath string) (*StageRig, *StageRigError) {
	if e := checkSafeRelPath("rig_path", rigPath); e != nil {
		return nil, e
	}
	size, symlink, err := src.Lstat(rigPath)
	if symlink {
		return nil, rigErr("rig_path", "symlink is not allowed")
	}
	if err != nil {
		return nil, rigErr("rig_path", "stage rig not found")
	}
	if size > maxStageRigBytes {
		return nil, rigErr("rig_path", "stage rig exceeds %d bytes", maxStageRigBytes)
	}
	rc, err := src.Open(rigPath)
	if err != nil {
		return nil, rigErr("rig_path", "stage rig unreadable")
	}
	raw, err := io.ReadAll(io.LimitReader(rc, maxStageRigBytes+1))
	_ = rc.Close()
	if err != nil || len(raw) > maxStageRigBytes {
		return nil, rigErr("rig_path", "stage rig unreadable")
	}
	return ValidateStageRig(raw, src)
}

// ValidateStageRig validates raw stage_rig.json bytes against src.
func ValidateStageRig(raw []byte, src StagePackageSource) (*StageRig, *StageRigError) {
	if len(raw) == 0 || len(raw) > maxStageRigBytes {
		return nil, rigErr("$", "stage rig must be 1..%d bytes", maxStageRigBytes)
	}
	if !utf8.Valid(raw) {
		return nil, rigErr("$", "stage rig must be valid UTF-8")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return nil, rigErr("$", "malformed JSON")
	}
	if dec.More() {
		return nil, rigErr("$", "trailing data after JSON document")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, rigErr("$", "trailing data after JSON document")
	}
	w := rigWalker{}
	rig := &StageRig{}
	obj, e := w.object("$", root, []string{"schema_version", "backdrop", "color_pipeline", "lights", "cameras", "material_overrides", "environment", "debug_session", "debug_views", "room_rects_xz", "agx_mhc", "compensate_background"}, []string{"schema_version", "backdrop", "color_pipeline"})
	if e != nil {
		return nil, e
	}
	if rig.SchemaVersion, e = w.str("schema_version", obj["schema_version"]); e != nil {
		return nil, e
	}
	if rig.SchemaVersion != StageRigSchemaVersion {
		return nil, rigErr("schema_version", "must equal %q", StageRigSchemaVersion)
	}
	if e = w.backdrop(&rig.Backdrop, obj["backdrop"]); e != nil {
		return nil, e
	}
	if e = w.color(&rig.ColorPipeline, obj["color_pipeline"]); e != nil {
		return nil, e
	}
	if v, ok := obj["environment"]; ok {
		fields := []string{"intensity", "color", "background_srgb8"}
		env, err := w.object("environment", v, fields, fields)
		if err != nil {
			return nil, err
		}
		a := new(StageEnvironment)
		if a.Intensity, err = w.rangeNum("environment.intensity", env["intensity"], 0, 100); err != nil {
			return nil, err
		}
		for _, key := range fields[1:] {
			arr, err := w.vec("environment."+key, env[key], 3)
			if err != nil {
				return nil, err
			}
			for j, x := range arr {
				if key == "color" {
					if x < 0 || x > 1 {
						return nil, rigErr("environment.color", "linear components must be in [0,1]")
					}
					a.Color[j] = x
				} else {
					if x < 0 || x > 255 || x != math.Trunc(x) {
						return nil, rigErr("environment.background_srgb8", "expected RGB bytes")
					}
					a.Background[j] = uint8(x)
				}
			}
		}
		rig.Environment = a
	}
	if v, ok := obj["lights"]; ok {
		if rig.Lights, e = w.lights(v); e != nil {
			return nil, e
		}
	}
	if v, ok := obj["cameras"]; ok {
		if rig.Cameras, e = w.cameras(v); e != nil {
			return nil, e
		}
	}
	for key, field := range map[string]*bool{"debug_session": &rig.DebugSession, "agx_mhc": &rig.AgxMHC, "compensate_background": &rig.CompensateBackground} {
		if v, ok := obj[key]; ok {
			flag, valid := v.(bool)
			if !valid {
				return nil, rigErr(key, "expected boolean")
			}
			*field = flag
		}
	}
	if rig.CompensateBackground && (rig.Environment == nil || rig.ColorPipeline.WhiteTempK == nil) {
		return nil, rigErr("compensate_background", "requires white_temp_k and environment")
	}
	if v, ok := obj["room_rects_xz"]; ok {
		rects, valid := v.([]any)
		if !valid || len(rects) < 1 || len(rects) > 64 {
			return nil, rigErr("room_rects_xz", "expected 1..64 rectangles")
		}
		for _, r := range rects {
			a, err := w.vec("room_rects_xz", r, 4)
			if err != nil {
				return nil, err
			}
			if a[0] >= a[2] || a[1] >= a[3] || a[0] < -10000 || a[1] < -10000 || a[2] > 10000 || a[3] > 10000 {
				return nil, rigErr("room_rects_xz", "invalid bounds")
			}
			rig.RoomRectsXZ = append(rig.RoomRectsXZ, [4]float64(a))
		}
	}
	if v, ok := obj["debug_views"]; ok {
		views, valid := v.(map[string]any)
		if !valid || !rig.DebugSession || len(views) == 0 {
			return nil, rigErr("debug_views", "requires debug session and camera presets")
		}
		ids := map[string]bool{}
		for _, c := range rig.Cameras {
			ids[c.CameraID] = true
		}
		rig.DebugViews = map[string]string{}
		for k, v := range views {
			if !ids[k] {
				return nil, rigErr("debug_views", "unknown camera")
			}
			mode, _ := v.(string)
			switch mode {
			case "scene", "surface", "hit", "white_off", "film", "agx":
				rig.DebugViews[k] = mode
			default:
				return nil, rigErr("debug_views", "unknown view")
			}
		}
	}
	if v, ok := obj["material_overrides"]; ok {
		if rig.MaterialOverrides, e = w.materials(v); e != nil {
			return nil, e
		}
	}
	// Referenced files: safe path, regular, non-symlink, declared hash == bytes.
	materials, e := verifyGLB(src, rig.Backdrop.SceneGLB)
	if e != nil {
		return nil, e
	}
	rig.SceneMaterials = materials
	if rig.Backdrop.SceneSPZ != nil {
		if _, e = verifyPackageFile(src, "backdrop.scene_spz", *rig.Backdrop.SceneSPZ, maxSceneSPZBytes); e != nil {
			return nil, e
		}
	}
	known := map[string]bool{}
	for _, m := range materials {
		known[m] = true
	}
	for i, m := range rig.MaterialOverrides {
		if !known[m.MaterialName] {
			return nil, rigErr(fmt.Sprintf("material_overrides[%d].material_name", i), "material slot %q not present in scene.glb", m.MaterialName)
		}
	}
	sum := sha256.Sum256(raw)
	rig.RigSHA256 = hex.EncodeToString(sum[:])
	return rig, nil
}

type rigWalker struct{}

func (rigWalker) object(field string, v any, allowed, required []string) (map[string]any, *StageRigError) {
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, rigErr(field, "must be an object")
	}
	allow := map[string]bool{}
	for _, k := range allowed {
		allow[k] = true
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !allow[k] {
			return nil, rigErr(joinField(field, k), "unknown field")
		}
	}
	for _, k := range required {
		if _, ok := obj[k]; !ok {
			return nil, rigErr(joinField(field, k), "required")
		}
	}
	return obj, nil
}

func joinField(parent, child string) string {
	if parent == "$" || parent == "" {
		return child
	}
	return parent + "." + child
}

func (rigWalker) str(field string, v any) (string, *StageRigError) {
	s, ok := v.(string)
	if !ok {
		return "", rigErr(field, "must be a string")
	}
	return s, nil
}

func (rigWalker) num(field string, v any) (float64, *StageRigError) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, rigErr(field, "must be a finite number")
	}
	f, err := strconv.ParseFloat(n.String(), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, rigErr(field, "must be a finite number")
	}
	return f, nil
}

func (w rigWalker) rangeNum(field string, v any, lo, hi float64) (float64, *StageRigError) {
	f, e := w.num(field, v)
	if e != nil {
		return 0, e
	}
	if f < lo || f > hi {
		return 0, rigErr(field, "must be within [%g, %g]", lo, hi)
	}
	return f, nil
}

func (w rigWalker) positive(field string, v any) (float64, *StageRigError) {
	f, e := w.num(field, v)
	if e != nil {
		return 0, e
	}
	if f <= 0 {
		return 0, rigErr(field, "must be > 0")
	}
	return f, nil
}

func (w rigWalker) nonNegative(field string, v any) (float64, *StageRigError) {
	f, e := w.num(field, v)
	if e != nil {
		return 0, e
	}
	if f < 0 {
		return 0, rigErr(field, "must be >= 0")
	}
	return f, nil
}

func (w rigWalker) vec(field string, v any, n int) ([]float64, *StageRigError) {
	arr, ok := v.([]any)
	if !ok || len(arr) != n {
		return nil, rigErr(field, "must be an array of %d finite numbers", n)
	}
	out := make([]float64, n)
	for i, x := range arr {
		f, e := w.num(fmt.Sprintf("%s[%d]", field, i), x)
		if e != nil {
			return nil, e
		}
		out[i] = f
	}
	return out, nil
}

func (w rigWalker) quat(field string, v any) ([4]float64, *StageRigError) {
	q, e := w.vec(field, v, 4)
	if e != nil {
		return [4]float64{}, e
	}
	norm := math.Sqrt(q[0]*q[0] + q[1]*q[1] + q[2]*q[2] + q[3]*q[3])
	if math.Abs(norm-1) > 1e-3 {
		return [4]float64{}, rigErr(field, "must be a unit quaternion (|q|=%.6f)", norm)
	}
	return [4]float64{q[0], q[1], q[2], q[3]}, nil
}

func (w rigWalker) id(field string, v any) (string, *StageRigError) {
	s, e := w.str(field, v)
	if e != nil {
		return "", e
	}
	if !stageIDPattern.MatchString(s) {
		return "", rigErr(field, "must match %s", stageIDPattern.String())
	}
	return s, nil
}

func (w rigWalker) fileRef(field string, v any, requireSize bool) (StageRigFileRef, *StageRigError) {
	allowed := []string{"path", "sha256", "size_bytes"}
	obj, e := w.object(field, v, allowed, []string{"path", "sha256"})
	if e != nil {
		return StageRigFileRef{}, e
	}
	var ref StageRigFileRef
	if ref.Path, e = w.str(joinField(field, "path"), obj["path"]); e != nil {
		return ref, e
	}
	if e = checkSafeRelPath(joinField(field, "path"), ref.Path); e != nil {
		return ref, e
	}
	if ref.SHA256, e = w.str(joinField(field, "sha256"), obj["sha256"]); e != nil {
		return ref, e
	}
	if !sha256LowerPattern.MatchString(ref.SHA256) {
		return ref, rigErr(joinField(field, "sha256"), "must be 64 lowercase hex characters")
	}
	if sz, ok := obj["size_bytes"]; ok {
		f, e := w.positive(joinField(field, "size_bytes"), sz)
		if e != nil {
			return ref, e
		}
		if f != math.Trunc(f) || f > maxSceneGLBBytes {
			return ref, rigErr(joinField(field, "size_bytes"), "must be a positive integer")
		}
		ref.SizeBytes = int64(f)
	} else if requireSize {
		return ref, rigErr(joinField(field, "size_bytes"), "required")
	}
	return ref, nil
}

func (w rigWalker) backdrop(out *StageRigBackdrop, v any) *StageRigError {
	obj, e := w.object("backdrop", v, []string{"scene_glb", "scene_spz", "skyline_min_radius_m"}, []string{"scene_glb"})
	if e != nil {
		return e
	}
	if out.SceneGLB, e = w.fileRef("backdrop.scene_glb", obj["scene_glb"], false); e != nil {
		return e
	}
	if !strings.HasSuffix(strings.ToLower(out.SceneGLB.Path), ".glb") {
		return rigErr("backdrop.scene_glb.path", "must reference a .glb file")
	}
	if spz, ok := obj["scene_spz"]; ok {
		ref, e := w.fileRef("backdrop.scene_spz", spz, false)
		if e != nil {
			return e
		}
		if ref.SizeBytes > maxSceneSPZBytes {
			return rigErr("backdrop.scene_spz.size_bytes", "must be <= %d", maxSceneSPZBytes)
		}
		out.SceneSPZ = &ref
		r, ok := obj["skyline_min_radius_m"]
		if !ok {
			return rigErr("backdrop.skyline_min_radius_m", "required when scene_spz is present")
		}
		f, e := w.positive("backdrop.skyline_min_radius_m", r)
		if e != nil {
			return e
		}
		out.SkylineMinRadiusM = &f
	} else if r, ok := obj["skyline_min_radius_m"]; ok {
		f, e := w.positive("backdrop.skyline_min_radius_m", r)
		if e != nil {
			return e
		}
		out.SkylineMinRadiusM = &f
	}
	return nil
}

func (w rigWalker) color(out *StageRigColor, v any) *StageRigError {
	obj, e := w.object("color_pipeline", v, []string{"working_space", "view_transform", "manual_ev100", "auto_exposure", "white_temp_k"}, []string{"working_space", "view_transform", "manual_ev100"})
	if e != nil {
		return e
	}
	if out.WorkingSpace, e = w.str("color_pipeline.working_space", obj["working_space"]); e != nil {
		return e
	}
	if out.WorkingSpace != "Rec.709" {
		return rigErr("color_pipeline.working_space", "must equal \"Rec.709\"")
	}
	if out.ViewTransform, e = w.str("color_pipeline.view_transform", obj["view_transform"]); e != nil {
		return e
	}
	if out.ViewTransform != "AgX_Base_sRGB" {
		return rigErr("color_pipeline.view_transform", "must equal \"AgX_Base_sRGB\"")
	}
	if out.ManualEV100, e = w.rangeNum("color_pipeline.manual_ev100", obj["manual_ev100"], -6, 16); e != nil {
		return e
	}
	if t, ok := obj["white_temp_k"]; ok {
		value, err := w.rangeNum("color_pipeline.white_temp_k", t, 1800, 12000)
		if err != nil {
			return err
		}
		out.WhiteTempK = &value
	}
	if ae, ok := obj["auto_exposure"]; ok {
		if b, isBool := ae.(bool); !isBool || b {
			return rigErr("color_pipeline.auto_exposure", "auto exposure is forbidden; must be false")
		}
	}
	return nil
}

func (w rigWalker) lights(v any) ([]StageRigLight, *StageRigError) {
	arr, ok := v.([]any)
	if !ok {
		return nil, rigErr("lights", "must be an array")
	}
	if len(arr) > maxRigLights {
		return nil, rigErr("lights", "at most %d lights", maxRigLights)
	}
	seen := map[string]bool{}
	out := make([]StageRigLight, 0, len(arr))
	for i, item := range arr {
		f := fmt.Sprintf("lights[%d]", i)
		obj, e := w.object(f, item, []string{"light_id", "kind", "position_m", "rotation_xyzw", "illuminance_lux", "luminous_intensity_cd", "luminous_flux_lm", "kelvin", "tint_rgb", "cast_shadows", "volumetric_scattering_intensity", "fixture_node_name", "enabled", "width_m", "height_m", "source_radius_m", "visible_glossy"}, []string{"light_id", "kind", "position_m", "rotation_xyzw", "kelvin", "tint_rgb", "cast_shadows", "volumetric_scattering_intensity"})
		if e != nil {
			return nil, e
		}
		var l StageRigLight
		if l.LightID, e = w.id(f+".light_id", obj["light_id"]); e != nil {
			return nil, e
		}
		if seen[l.LightID] {
			return nil, rigErr(f+".light_id", "duplicate light_id %q", l.LightID)
		}
		seen[l.LightID] = true
		if l.Kind, e = w.str(f+".kind", obj["kind"]); e != nil {
			return nil, e
		}
		switch l.Kind {
		case "directional", "point", "spot", "rect":
		default:
			return nil, rigErr(f+".kind", "must be one of directional|point|spot|rect")
		}
		p, e := w.vec(f+".position_m", obj["position_m"], 3)
		if e != nil {
			return nil, e
		}
		l.PositionM = [3]float64{p[0], p[1], p[2]}
		if l.RotationXYZW, e = w.quat(f+".rotation_xyzw", obj["rotation_xyzw"]); e != nil {
			return nil, e
		}
		photometric := 0
		for _, key := range []string{"illuminance_lux", "luminous_intensity_cd", "luminous_flux_lm"} {
			raw, ok := obj[key]
			if !ok {
				continue
			}
			photometric++
			val, e := w.nonNegative(f+"."+key, raw)
			if e != nil {
				return nil, e
			}
			switch key {
			case "illuminance_lux":
				if l.Kind != "directional" {
					return nil, rigErr(f+"."+key, "only directional lights use illuminance_lux")
				}
				l.IlluminanceLux = &val
			case "luminous_intensity_cd":
				if l.Kind == "directional" {
					return nil, rigErr(f+"."+key, "directional lights must use illuminance_lux")
				}
				l.LuminousIntensityCd = &val
			case "luminous_flux_lm":
				if l.Kind == "directional" {
					return nil, rigErr(f+"."+key, "directional lights must use illuminance_lux")
				}
				l.LuminousFluxLm = &val
			}
		}
		if photometric != 1 {
			return nil, rigErr(f, "exactly one photometric quantity (illuminance_lux | luminous_intensity_cd | luminous_flux_lm) is required")
		}
		for _, dim := range []struct {
			name    string
			target  **float64
			allowed bool
		}{
			{"width_m", &l.WidthM, l.Kind == "rect"}, {"height_m", &l.HeightM, l.Kind == "rect"},
			{"source_radius_m", &l.SourceRadiusM, l.Kind == "point" || l.Kind == "spot"},
		} {
			if raw, ok := obj[dim.name]; ok {
				if !dim.allowed {
					return nil, rigErr(f+"."+dim.name, "incompatible light kind")
				}
				value, err := w.rangeNum(f+"."+dim.name, raw, 0.0001, 100)
				if err != nil {
					return nil, err
				}
				*dim.target = &value
			}
		}
		if (l.WidthM == nil) != (l.HeightM == nil) {
			return nil, rigErr(f, "rect dimensions must be paired")
		}
		if l.Kelvin, e = w.rangeNum(f+".kelvin", obj["kelvin"], 1800, 12000); e != nil {
			return nil, e
		}
		tint, e := w.vec(f+".tint_rgb", obj["tint_rgb"], 3)
		if e != nil {
			return nil, e
		}
		for j, c := range tint {
			if c < 0 || c > 1 {
				return nil, rigErr(fmt.Sprintf("%s.tint_rgb[%d]", f, j), "must be normalized linear Rec.709 within [0, 1]")
			}
		}
		l.TintRGB = [3]float64{tint[0], tint[1], tint[2]}
		cs, isBool := obj["cast_shadows"].(bool)
		if !isBool {
			return nil, rigErr(f+".cast_shadows", "must be a boolean")
		}
		l.CastShadows = cs
		if l.VolumetricScatteringIntensity, e = w.nonNegative(f+".volumetric_scattering_intensity", obj["volumetric_scattering_intensity"]); e != nil {
			return nil, e
		}
		if fx, ok := obj["fixture_node_name"]; ok {
			if l.FixtureNodeName, e = w.str(f+".fixture_node_name", fx); e != nil {
				return nil, e
			}
			if l.FixtureNodeName == "" || len(l.FixtureNodeName) > 256 || strings.ContainsRune(l.FixtureNodeName, 0) {
				return nil, rigErr(f+".fixture_node_name", "must be 1..256 printable characters")
			}
		}
		if v, ok := obj["visible_glossy"]; ok {
			flag, valid := v.(bool)
			if !valid {
				return nil, rigErr(f+".visible_glossy", "expected boolean")
			}
			l.VisibleGlossy = &flag
		}
		if en, ok := obj["enabled"]; ok {
			b, isBool := en.(bool)
			if !isBool {
				return nil, rigErr(f+".enabled", "must be a boolean")
			}
			l.Enabled = &b
		}
		out = append(out, l)
	}
	return out, nil
}

func (w rigWalker) cameras(v any) ([]StageRigCamera, *StageRigError) {
	arr, ok := v.([]any)
	if !ok {
		return nil, rigErr("cameras", "must be an array")
	}
	if len(arr) > maxRigCameras {
		return nil, rigErr("cameras", "at most %d cameras", maxRigCameras)
	}
	seen := map[string]bool{}
	out := make([]StageRigCamera, 0, len(arr))
	for i, item := range arr {
		f := fmt.Sprintf("cameras[%d]", i)
		obj, e := w.object(f, item, []string{"camera_id", "position_m", "rotation_xyzw", "sensor_width_mm", "sensor_height_mm", "focal_length_mm", "sensor_fit", "clip_near_m", "clip_far_m"}, []string{"camera_id", "position_m", "rotation_xyzw", "sensor_width_mm", "sensor_height_mm", "focal_length_mm", "sensor_fit", "clip_near_m", "clip_far_m"})
		if e != nil {
			return nil, e
		}
		var c StageRigCamera
		if c.CameraID, e = w.id(f+".camera_id", obj["camera_id"]); e != nil {
			return nil, e
		}
		if seen[c.CameraID] {
			return nil, rigErr(f+".camera_id", "duplicate camera_id %q", c.CameraID)
		}
		seen[c.CameraID] = true
		p, e := w.vec(f+".position_m", obj["position_m"], 3)
		if e != nil {
			return nil, e
		}
		c.PositionM = [3]float64{p[0], p[1], p[2]}
		if c.RotationXYZW, e = w.quat(f+".rotation_xyzw", obj["rotation_xyzw"]); e != nil {
			return nil, e
		}
		if c.SensorWidthMM, e = w.positive(f+".sensor_width_mm", obj["sensor_width_mm"]); e != nil {
			return nil, e
		}
		if c.SensorHeightMM, e = w.positive(f+".sensor_height_mm", obj["sensor_height_mm"]); e != nil {
			return nil, e
		}
		if c.FocalLengthMM, e = w.positive(f+".focal_length_mm", obj["focal_length_mm"]); e != nil {
			return nil, e
		}
		if c.SensorFit, e = w.str(f+".sensor_fit", obj["sensor_fit"]); e != nil {
			return nil, e
		}
		if c.SensorFit != "HORIZONTAL" {
			return nil, rigErr(f+".sensor_fit", "must equal \"HORIZONTAL\"")
		}
		if c.ClipNearM, e = w.positive(f+".clip_near_m", obj["clip_near_m"]); e != nil {
			return nil, e
		}
		if c.ClipFarM, e = w.positive(f+".clip_far_m", obj["clip_far_m"]); e != nil {
			return nil, e
		}
		if c.ClipFarM <= c.ClipNearM {
			return nil, rigErr(f+".clip_far_m", "must be greater than clip_near_m")
		}
		out = append(out, c)
	}
	return out, nil
}

func (w rigWalker) materials(v any) ([]StageRigMaterialRef, *StageRigError) {
	arr, ok := v.([]any)
	if !ok {
		return nil, rigErr("material_overrides", "must be an array")
	}
	if len(arr) > maxRigMaterials {
		return nil, rigErr("material_overrides", "at most %d overrides", maxRigMaterials)
	}
	seen := map[string]bool{}
	out := make([]StageRigMaterialRef, 0, len(arr))
	for i, item := range arr {
		f := fmt.Sprintf("material_overrides[%d]", i)
		obj, e := w.object(f, item, []string{"material_name", "material_role"}, []string{"material_name", "material_role"})
		if e != nil {
			return nil, e
		}
		var m StageRigMaterialRef
		if m.MaterialName, e = w.str(f+".material_name", obj["material_name"]); e != nil {
			return nil, e
		}
		if m.MaterialName == "" || len(m.MaterialName) > 256 || strings.ContainsRune(m.MaterialName, 0) {
			return nil, rigErr(f+".material_name", "must be 1..256 characters")
		}
		if seen[m.MaterialName] {
			return nil, rigErr(f+".material_name", "duplicate material override")
		}
		seen[m.MaterialName] = true
		if m.MaterialRole, e = w.str(f+".material_role", obj["material_role"]); e != nil {
			return nil, e
		}
		if !StageMaterialRoles[m.MaterialRole] {
			return nil, rigErr(f+".material_role", "unknown material_role %q (allowed: architectural_thin_glass|dithered_decal_blend|standard_pbr|subsurface_opal_lamp|wet_clearcoat_normal)", m.MaterialRole)
		}
		out = append(out, m)
	}
	return out, nil
}

// checkSafeRelPath rejects absolute, traversing, encoded, NUL-bearing, or
// otherwise non-canonical relative paths.
func checkSafeRelPath(field, p string) *StageRigError {
	if p == "" || len(p) > 512 {
		return rigErr(field, "must be a non-empty relative path")
	}
	if strings.ContainsRune(p, 0) || strings.ContainsAny(p, "\\:") {
		return rigErr(field, "contains a forbidden character")
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return rigErr(field, "contains a control character")
		}
	}
	if strings.Contains(p, "%") {
		if decoded, err := url.PathUnescape(p); err != nil || decoded != p {
			return rigErr(field, "percent-encoded paths are forbidden")
		}
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, "~") || filepath.IsAbs(p) {
		return rigErr(field, "absolute paths are forbidden")
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return rigErr(field, "path traversal or empty segment is forbidden")
		}
	}
	if path.Clean(p) != p {
		return rigErr(field, "path must be canonical")
	}
	return nil
}

func verifyPackageFile(src StagePackageSource, field string, ref StageRigFileRef, limit int64) ([]byte, *StageRigError) {
	size, symlink, err := src.Lstat(ref.Path)
	if symlink {
		return nil, rigErr(field+".path", "symlink is not allowed")
	}
	if err != nil {
		return nil, rigErr(field+".path", "referenced file not found in set package")
	}
	if size <= 0 || size > limit {
		return nil, rigErr(field+".path", "file size must be within 1..%d bytes", limit)
	}
	if ref.SizeBytes > 0 && ref.SizeBytes != size {
		return nil, rigErr(field+".size_bytes", "declared size %d differs from actual %d", ref.SizeBytes, size)
	}
	rc, err := src.Open(ref.Path)
	if err != nil {
		return nil, rigErr(field+".path", "referenced file unreadable")
	}
	defer rc.Close()
	h := sha256.New()
	var head bytes.Buffer
	const keep = 64 << 20
	n, err := io.Copy(io.MultiWriter(h, &limitedBuffer{buf: &head, max: keep}), io.LimitReader(rc, limit+1))
	if err != nil || n != size {
		return nil, rigErr(field+".path", "referenced file unreadable")
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != ref.SHA256 {
		return nil, rigErr(field+".sha256", "declared sha256 does not match file content")
	}
	return head.Bytes(), nil
}

type limitedBuffer struct {
	buf *bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.max - l.buf.Len(); room > 0 {
		if len(p) > room {
			l.buf.Write(p[:room])
		} else {
			l.buf.Write(p)
		}
	}
	return len(p), nil
}

// verifyGLB checks the scene.glb container header and extracts material names.
func verifyGLB(src StagePackageSource, ref StageRigFileRef) ([]string, *StageRigError) {
	head, e := verifyPackageFile(src, "backdrop.scene_glb", ref, maxSceneGLBBytes)
	if e != nil {
		return nil, e
	}
	if len(head) < 20 || string(head[:4]) != "glTF" {
		return nil, rigErr("backdrop.scene_glb.path", "not a binary glTF (missing glTF magic)")
	}
	if binary.LittleEndian.Uint32(head[4:8]) != 2 {
		return nil, rigErr("backdrop.scene_glb.path", "glTF container version must be 2")
	}
	chunkLen := int(binary.LittleEndian.Uint32(head[12:16]))
	if string(head[16:20]) != "JSON" || chunkLen <= 0 || 20+chunkLen > len(head) {
		return nil, rigErr("backdrop.scene_glb.path", "glTF JSON chunk missing or truncated")
	}
	var doc struct {
		Asset struct {
			Version string `json:"version"`
		} `json:"asset"`
		Materials []struct {
			Name string `json:"name"`
		} `json:"materials"`
	}
	if err := json.Unmarshal(bytes.TrimRight(head[20:20+chunkLen], " \x00"), &doc); err != nil {
		return nil, rigErr("backdrop.scene_glb.path", "glTF JSON chunk malformed")
	}
	if !strings.HasPrefix(doc.Asset.Version, "2.") {
		return nil, rigErr("backdrop.scene_glb.path", "glTF asset.version must be 2.x")
	}
	names := make([]string, 0, len(doc.Materials))
	for _, m := range doc.Materials {
		names = append(names, m.Name)
	}
	return names, nil
}
