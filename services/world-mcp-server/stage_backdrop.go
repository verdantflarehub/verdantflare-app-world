package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// L0 backdrop (live-stage workbench, T3.4-r1): the browser renders the set's scene.glb / scene.spz
// on the client before any L1 session exists. This read-only action resolves the files the
// stage rig names into project content refs; the browser then downloads them through the
// Studio artifact.read capability with the same project/revision access. Nothing is cooked,
// leased or downloaded server-side beyond rig/stage_rig.json.

const maxStageRigJSONBytes = 1 << 20

type stageBackdropFile struct {
	Path       string     `json:"path"`
	SHA256     string     `json:"sha256"`
	SizeBytes  int64      `json:"size_bytes,omitempty"`
	ContentRef ContentRef `json:"content_ref"`
}

// StageBackdropView is the L0 preview description of one set revision.
type StageBackdropView struct {
	ProjectID     string             `json:"project_id"`
	SetRevisionID string             `json:"set_revision_id"`
	SceneGLB      stageBackdropFile  `json:"scene_glb"`
	SceneSPZ      *stageBackdropFile `json:"scene_spz,omitempty"`
	Cameras       []StageRigCamera   `json:"cameras"`
	ManualEV100   float64            `json:"manual_ev100"`
}

// stageFileRefSource is implemented by package sources that know each file's content ref.
type stageFileRefSource interface {
	fileRef(rel string) (ProjectFile, bool)
}

func (a *artifactPackageSource) fileRef(rel string) (ProjectFile, bool) {
	f, ok := a.files[rel]
	return f, ok
}

// Backdrop resolves the backdrop files of a set revision for L0 client-side preview.
func (cp *StageControlPlane) Backdrop(ctx context.Context, auth Authority, projectID, setRevisionID string) (StageBackdropView, error) {
	if projectID == "" || setRevisionID == "" {
		return StageBackdropView{}, stageBadRequest("INVALID_ARGUMENT", "set_revision_id", "project_id and set_revision_id are required")
	}
	if cp.Packages == nil {
		return StageBackdropView{}, stageErr(http.StatusServiceUnavailable, "DEPENDENCY_UNAVAILABLE", "set package services unavailable")
	}
	src, rigPath, err := cp.Packages.Load(ctx, auth, projectID, setRevisionID)
	if err != nil {
		return StageBackdropView{}, err
	}
	refs, ok := src.(stageFileRefSource)
	if !ok {
		return StageBackdropView{}, stageErr(http.StatusServiceUnavailable, "DEPENDENCY_UNAVAILABLE", "set package source cannot resolve content refs")
	}
	rc, err := src.Open(rigPath)
	if err != nil {
		return StageBackdropView{}, err
	}
	raw, err := io.ReadAll(io.LimitReader(rc, maxStageRigJSONBytes+1))
	_ = rc.Close()
	if err != nil {
		return StageBackdropView{}, err
	}
	if len(raw) > maxStageRigJSONBytes {
		return StageBackdropView{}, &StageRigError{FieldPath: "rig_path", Reason: "stage_rig.json too large"}
	}
	var rig StageRig
	if err := json.Unmarshal(raw, &rig); err != nil {
		return StageBackdropView{}, &StageRigError{FieldPath: "rig_path", Reason: "stage_rig.json is not valid JSON"}
	}
	resolve := func(field string, ref StageRigFileRef) (stageBackdropFile, error) {
		rel := strings.TrimPrefix(ref.Path, "./")
		f, ok := refs.fileRef(rel)
		if !ok || !f.ContentRef.Valid() {
			return stageBackdropFile{}, &StageRigError{FieldPath: field + ".path", Reason: "file is not in the set revision"}
		}
		return stageBackdropFile{Path: rel, SHA256: ref.SHA256, SizeBytes: ref.SizeBytes, ContentRef: f.ContentRef}, nil
	}
	view := StageBackdropView{ProjectID: projectID, SetRevisionID: setRevisionID, Cameras: rig.Cameras, ManualEV100: rig.ColorPipeline.ManualEV100}
	if view.Cameras == nil {
		view.Cameras = []StageRigCamera{}
	}
	if view.SceneGLB, err = resolve("backdrop.scene_glb", rig.Backdrop.SceneGLB); err != nil {
		return StageBackdropView{}, err
	}
	if rig.Backdrop.SceneSPZ != nil {
		spz, err := resolve("backdrop.scene_spz", *rig.Backdrop.SceneSPZ)
		if err != nil {
			return StageBackdropView{}, err
		}
		view.SceneSPZ = &spz
	}
	return view, nil
}
