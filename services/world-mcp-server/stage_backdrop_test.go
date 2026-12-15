package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
)

type fakeBackdropSource struct {
	rig   string
	files map[string]ProjectFile
}

func (f fakeBackdropSource) Lstat(rel string) (int64, bool, error) { return 0, false, nil }
func (f fakeBackdropSource) Open(rel string) (io.ReadCloser, error) {
	if rel != stageRigRelPath {
		return nil, errNotFound
	}
	return io.NopCloser(bytes.NewBufferString(f.rig)), nil
}
func (f fakeBackdropSource) fileRef(rel string) (ProjectFile, bool) {
	p, ok := f.files[rel]
	return p, ok
}

type fakeBackdropLoader struct {
	src StagePackageSource
	err error
}

func (l fakeBackdropLoader) Load(ctx context.Context, auth Authority, projectID, setRevisionID string) (StagePackageSource, string, error) {
	return l.src, stageRigRelPath, l.err
}

func ref(n string) ContentRef {
	return ContentRef{StoreID: "01900000-0000-7000-8000-00000000000" + n, ArtifactID: "01900000-0000-7000-8000-0000000000a" + n, VersionID: "01900000-0000-7000-8000-0000000000b" + n}
}

const backdropRig = `{"schema_version":"1.0","backdrop":{"scene_glb":{"path":"backdrop/scene.glb","sha256":"aa"},"scene_spz":{"path":"backdrop/scene.spz","sha256":"bb"}},
"color_pipeline":{"working_space":"acescg","view_transform":"agx","manual_ev100":6.5},"lights":[],
"cameras":[{"camera_id":"cam_dolly_main","position_m":[-16,1.6,6],"rotation_xyzw":[0,0.94,0,0.34],"sensor_width_mm":36,"sensor_height_mm":20.25,"focal_length_mm":35}]}`

func TestStageBackdropResolvesRigFilesToContentRefs(t *testing.T) {
	src := fakeBackdropSource{rig: backdropRig, files: map[string]ProjectFile{
		"backdrop/scene.glb": {Path: "backdrop/scene.glb", ContentRef: ref("1")},
		"backdrop/scene.spz": {Path: "backdrop/scene.spz", ContentRef: ref("2")},
	}}
	cp := &StageControlPlane{Packages: fakeBackdropLoader{src: src}}
	v, err := cp.Backdrop(context.Background(), Authority{}, "p", "r")
	if err != nil {
		t.Fatal(err)
	}
	if v.SceneGLB.ContentRef != ref("1") || v.SceneSPZ == nil || v.SceneSPZ.ContentRef != ref("2") || v.SceneGLB.SHA256 != "aa" {
		t.Fatalf("unexpected refs: %+v", v)
	}
	if len(v.Cameras) != 1 || v.Cameras[0].CameraID != "cam_dolly_main" || v.ManualEV100 != 6.5 {
		t.Fatalf("unexpected cameras/ev: %+v", v)
	}
}

func TestStageBackdropFailsClosed(t *testing.T) {
	missing := fakeBackdropSource{rig: backdropRig, files: map[string]ProjectFile{"backdrop/scene.glb": {ContentRef: ref("1")}}}
	cp := &StageControlPlane{Packages: fakeBackdropLoader{src: missing}}
	var rigErr *StageRigError
	if _, err := cp.Backdrop(context.Background(), Authority{}, "p", "r"); !errors.As(err, &rigErr) || rigErr.FieldPath != "backdrop.scene_spz.path" {
		t.Fatalf("missing spz must fail with field path, got %v", err)
	}
	denied := errors.New("FORBIDDEN")
	cp = &StageControlPlane{Packages: fakeBackdropLoader{err: denied}}
	if _, err := cp.Backdrop(context.Background(), Authority{}, "p", "r"); !errors.Is(err, denied) {
		t.Fatalf("project access errors must propagate, got %v", err)
	}
	if _, err := (&StageControlPlane{}).Backdrop(context.Background(), Authority{}, "", "r"); err == nil {
		t.Fatal("empty project must be rejected")
	}
	bad := fakeBackdropSource{rig: "{", files: map[string]ProjectFile{}}
	if _, err := (&StageControlPlane{Packages: fakeBackdropLoader{src: bad}}).Backdrop(context.Background(), Authority{}, "p", "r"); !errors.As(err, &rigErr) {
		t.Fatalf("invalid rig JSON must fail as a rig error, got %v", err)
	}
}
