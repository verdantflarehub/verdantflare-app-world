package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// StageCookBaseInput pins one Studio Artifact version used as a fixed Cook input.
type StageCookBaseInput struct {
	Ref       ContentRef `json:"ref"`
	SHA256    string     `json:"sha256"`               // digest of the stored (compressed) bytes
	TarSHA256 string     `json:"tar_sha256,omitempty"` // digest of the decompressed tar (project only)
	MaxBytes  int64      `json:"max_bytes"`
}

// StageCookBaseConfig is read from WORLD_STAGE_COOK_BASE (JSON) and names the
// Cook mother project (tar.gz) and GPU PSO recordings (zip) Artifact versions.
type StageCookBaseConfig struct {
	ProjectID  string             `json:"project_id"`
	Project    StageCookBaseInput `json:"project"`
	Recordings StageCookBaseInput `json:"recordings"`
}

// StageCookBase downloads the fixed Cook inputs by Artifact version, verifies
// every digest and atomically publishes them under Root/<ID>/ for the replay
// coordinator (project/ and recordings/). Published directories are reused.
type StageCookBase struct {
	Root      string
	Config    StageCookBaseConfig
	Artifacts ArtifactClient
	Timeout   time.Duration

	mu      sync.Mutex
	running bool
	lastErr error
}

var digestRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (c StageCookBaseConfig) validate() error {
	if strings.TrimSpace(c.ProjectID) == "" {
		return errors.New("project_id is required")
	}
	for name, in := range map[string]StageCookBaseInput{"project": c.Project, "recordings": c.Recordings} {
		if !in.Ref.Valid() || !digestRE.MatchString(in.SHA256) || in.MaxBytes <= 0 {
			return fmt.Errorf("%s ref, sha256 and max_bytes are required", name)
		}
	}
	if !digestRE.MatchString(c.Project.TarSHA256) {
		return errors.New("project tar_sha256 is required")
	}
	return nil
}

// ID is the directory name: both pinned Artifact versions.
func (c StageCookBaseConfig) ID() string {
	return c.Project.Ref.VersionID + "_" + c.Recordings.Ref.VersionID
}

// ParseStageCookBase returns nil when raw is empty (feature disabled).
func ParseStageCookBase(root, raw string, artifacts ArtifactClient) (*StageCookBase, error) {
	if strings.TrimSpace(raw) == "" || strings.TrimSpace(root) == "" {
		return nil, nil
	}
	var cfg StageCookBaseConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return nil, fmt.Errorf("WORLD_STAGE_COOK_BASE: %w", err)
	}
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("WORLD_STAGE_COOK_BASE: %w", err)
	}
	return &StageCookBase{Root: root, Config: cfg, Artifacts: artifacts, Timeout: 30 * time.Minute}, nil
}

// Ensure reports ready | running | failed and starts one background download
// under the caller's authority when the base is not yet published. A failure
// is reported once; the next call retries.
func (b *StageCookBase) Ensure(auth Authority) (string, string) {
	final := filepath.Join(b.Root, b.Config.ID())
	if _, err := os.Stat(filepath.Join(final, "manifest.json")); err == nil {
		return "ready", ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.running {
		return "running", ""
	}
	if b.lastErr != nil {
		reason := "Stage Cook base inputs unavailable: " + b.lastErr.Error()
		b.lastErr = nil
		return "failed", reason
	}
	b.running = true
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), b.Timeout)
		defer cancel()
		err := b.publish(ctx, auth, final)
		b.mu.Lock()
		b.running, b.lastErr = false, err
		b.mu.Unlock()
	}()
	return "running", ""
}

func (b *StageCookBase) publish(ctx context.Context, auth Authority, final string) error {
	if err := os.MkdirAll(b.Root, 0o755); err != nil {
		return errors.New("base directory not writable")
	}
	tmp, err := os.MkdirTemp(b.Root, ".incoming-")
	if err != nil {
		return errors.New("base directory not writable")
	}
	defer os.RemoveAll(tmp)
	cfg := b.Config

	archive := filepath.Join(tmp, "project.tar.gz")
	if err := b.download(ctx, auth, cfg.Project, archive); err != nil {
		return fmt.Errorf("project: %w", err)
	}
	if err := extractTarGz(archive, filepath.Join(tmp, "project"), cfg.Project.TarSHA256); err != nil {
		return fmt.Errorf("project: %w", err)
	}
	os.Remove(archive)
	if _, err := os.Stat(filepath.Join(tmp, "project", "BistroStagePoC.uproject")); err != nil {
		return errors.New("project: BistroStagePoC.uproject missing")
	}

	recZip := filepath.Join(tmp, "recordings.zip")
	if err := b.download(ctx, auth, cfg.Recordings, recZip); err != nil {
		return fmt.Errorf("recordings: %w", err)
	}
	recs, err := extractRecordings(recZip, filepath.Join(tmp, "recordings"))
	if err != nil {
		return fmt.Errorf("recordings: %w", err)
	}
	os.Remove(recZip)

	manifest, _ := json.MarshalIndent(map[string]any{
		"schema_version": "vf-stage-cook-base/v1", "project_id": cfg.ProjectID,
		"project": cfg.Project, "recordings": cfg.Recordings, "recording_sha256": recs,
		"published_at": time.Now().UTC().Format(time.RFC3339),
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(tmp, "manifest.json"), manifest, 0o644); err != nil {
		return errors.New("manifest write failed")
	}
	// MkdirTemp creates 0700; the replay coordinator runs as a different user.
	if err := os.Chmod(tmp, 0o755); err != nil {
		return errors.New("publish chmod failed")
	}
	if err := os.Rename(tmp, final); err != nil {
		if _, serr := os.Stat(filepath.Join(final, "manifest.json")); serr == nil {
			return nil // a concurrent publisher won
		}
		return errors.New("publish rename failed")
	}
	return nil
}

func (b *StageCookBase) download(ctx context.Context, auth Authority, in StageCookBaseInput, dest string) error {
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return errors.New("temp file failed")
	}
	h := sha256.New()
	// Artifact requires X-Request-Id to be a UUID; mint one per download.
	auth.RequestID = uuid.Must(uuid.NewV7()).String()
	// Artifact access scopes come in pairs (project + revision); the base
	// inputs are not bound to a revision, so read them organization-scoped.
	_, derr := b.Artifacts.DownloadContent(ctx, auth, in.Ref, "", "", io.MultiWriter(f, h), in.MaxBytes)
	cerr := f.Close()
	if derr != nil {
		return fmt.Errorf("download failed (%v)", derr)
	}
	if cerr != nil {
		return errors.New("temp file failed")
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != in.SHA256 {
		return errors.New("artifact digest mismatch")
	}
	return nil
}

// safeJoin rejects absolute paths and any path escaping root.
func safeJoin(root, name string) (string, error) {
	slashed := strings.ReplaceAll(name, "\\", "/")
	if strings.HasPrefix(slashed, "/") || strings.Contains(name, "\x00") {
		return "", errors.New("member escapes base directory")
	}
	for _, part := range strings.Split(slashed, "/") {
		if part == ".." {
			return "", errors.New("member escapes base directory")
		}
	}
	clean := path.Clean("/" + slashed)
	if clean == "/" {
		return "", errors.New("invalid member path")
	}
	full := filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(clean, "/")))
	rel, err := filepath.Rel(root, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errors.New("member escapes base directory")
	}
	return full, nil
}

func extractTarGz(archive, dest, wantTarSHA string) error {
	f, err := os.Open(archive)
	if err != nil {
		return errors.New("archive open failed")
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return errors.New("archive is not gzip")
	}
	h := sha256.New()
	stream := io.TeeReader(gz, h)
	tr := tar.NewReader(stream)
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return errors.New("extract failed")
	}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return errors.New("corrupt tar")
		}
		target, err := safeJoin(dest, hdr.Name)
		if err != nil {
			if path.Clean(strings.TrimPrefix(hdr.Name, "./")) == "." {
				continue
			}
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return errors.New("extract failed")
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return errors.New("extract failed")
			}
			mode := os.FileMode(0o644)
			if hdr.Mode&0o111 != 0 {
				mode = 0o755
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
			if err != nil {
				return errors.New("extract failed")
			}
			_, cerr := io.Copy(out, tr)
			if err := out.Close(); err != nil || cerr != nil {
				return errors.New("extract failed")
			}
		default:
			return fmt.Errorf("unsupported tar member type %q", string(hdr.Typeflag))
		}
	}
	// Hash the full tar stream including end-of-archive padding.
	if _, err := io.Copy(io.Discard, stream); err != nil {
		return errors.New("corrupt gzip")
	}
	if hex.EncodeToString(h.Sum(nil)) != wantTarSHA {
		return errors.New("tar digest mismatch")
	}
	return nil
}

func extractRecordings(archive, dest string) ([]string, error) {
	raw, err := os.ReadFile(archive)
	if err != nil {
		return nil, errors.New("archive read failed")
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, errors.New("archive is not zip")
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return nil, errors.New("extract failed")
	}
	var digests []string
	for _, zf := range zr.File {
		name := path.Base(strings.ReplaceAll(zf.Name, "\\", "/"))
		if zf.FileInfo().IsDir() || !strings.HasSuffix(name, ".rec.upipelinecache") {
			continue
		}
		rc, err := zf.Open()
		if err != nil {
			return nil, errors.New("corrupt zip")
		}
		data, rerr := io.ReadAll(io.LimitReader(rc, 64<<20))
		rc.Close()
		if rerr != nil || len(data) == 0 {
			return nil, errors.New("corrupt zip")
		}
		if err := os.WriteFile(filepath.Join(dest, name), data, 0o644); err != nil {
			return nil, errors.New("extract failed")
		}
		sum := sha256.Sum256(data)
		digests = append(digests, hex.EncodeToString(sum[:]))
	}
	if len(digests) == 0 {
		return nil, errors.New("no PSO recordings in archive")
	}
	return digests, nil
}
