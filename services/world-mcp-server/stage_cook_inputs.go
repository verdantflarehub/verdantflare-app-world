package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func stageCookPackageID(revision, rigSHA, sceneSHA, base string) string {
	return sha256Hex([]byte(strings.Join([]string{revision, rigSHA, sceneSHA, base}, "\x00")))[:32]
}

// Publish only files read through the authorized revision. A concurrent reader
// sees either the complete package or no directory at all.
func publishStageCookInputs(root, id string, src StagePackageSource, rigPath string, rig *StageRig) error {
	final := filepath.Join(root, id)
	if info, err := os.Stat(final); err == nil && info.IsDir() {
		return nil
	}
	tmp, err := os.MkdirTemp(root, ".incoming-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	files := []StageRigFileRef{{Path: rigPath, SHA256: rig.RigSHA256}, rig.Backdrop.SceneGLB}
	if rig.Backdrop.SceneSPZ != nil {
		files = append(files, *rig.Backdrop.SceneSPZ)
	}
	for i, file := range files {
		dest := file.Path
		if i == 0 {
			dest = stageRigRelPath
		}
		if err := copyStageCookInput(tmp, dest, src, file); err != nil {
			return err
		}
	}
	if err := os.Chmod(tmp, 0755); err != nil {
		return err
	}
	if err := os.Rename(tmp, final); err != nil {
		if info, statErr := os.Stat(final); statErr != nil || !info.IsDir() {
			return err
		}
	}
	return nil
}

func copyStageCookInput(root, dest string, src StagePackageSource, file StageRigFileRef) error {
	if !filepath.IsLocal(filepath.FromSlash(dest)) {
		return fmt.Errorf("invalid stage input path")
	}
	input, err := src.Open(file.Path)
	if err != nil {
		return err
	}
	defer input.Close()
	target := filepath.Join(root, filepath.FromSlash(dest))
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return err
	}
	output, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	hash := sha256.New()
	_, err = io.Copy(io.MultiWriter(output, hash), input)
	closeErr := output.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if hex.EncodeToString(hash.Sum(nil)) != file.SHA256 {
		return fmt.Errorf("stage input digest mismatch")
	}
	return nil
}
