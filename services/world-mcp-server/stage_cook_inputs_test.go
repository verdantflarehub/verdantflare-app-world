package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStageCookInputPublication(t *testing.T) {
	root := t.TempDir()
	mesh := []byte("mesh fixture")
	rigBytes := []byte("rig fixture")
	src := MapPackageSource{Files: map[string][]byte{stageRigRelPath: rigBytes, "backdrop/scene.glb": mesh}}
	ref := StageRigFileRef{Path: "backdrop/scene.glb", SHA256: sha256Hex(mesh)}
	rig := &StageRig{RigSHA256: sha256Hex(rigBytes), Backdrop: StageRigBackdrop{SceneGLB: ref}}
	id := stageCookPackageID("revision", rig.RigSHA256, ref.SHA256, "")
	src.Files[ref.Path] = []byte("changed")
	if err := publishStageCookInputs(root, id, src, stageRigRelPath, rig); err == nil {
		t.Fatal("published mismatching mesh")
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("partial package after failure: %v, %v", entries, err)
	}
	src.Files[ref.Path] = mesh
	for i := 0; i < 2; i++ {
		if err := publishStageCookInputs(root, id, src, stageRigRelPath, rig); err != nil {
			t.Fatal(err)
		}
	}
	for path, expected := range src.Files {
		b, err := os.ReadFile(filepath.Join(root, id, path))
		if err != nil || string(b) != string(expected) {
			t.Fatalf("incorrect published input %s: %v", path, err)
		}
	}
}
