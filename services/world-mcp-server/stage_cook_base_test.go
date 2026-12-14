package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func buildTarGz(t *testing.T, members map[string]string, extra func(*tar.Writer)) (gz []byte, tarSHA string) {
	t.Helper()
	var tb bytes.Buffer
	tw := tar.NewWriter(&tb)
	for name, body := range members {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(body))
	}
	if extra != nil {
		extra(tw)
	}
	tw.Close()
	var gb bytes.Buffer
	zw := gzip.NewWriter(&gb)
	zw.Write(tb.Bytes())
	zw.Close()
	return gb.Bytes(), hexSHA(tb.Bytes())
}

func buildZip(t *testing.T, members map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	for name, body := range members {
		w, _ := zw.Create(name)
		w.Write([]byte(body))
	}
	zw.Close()
	return b.Bytes()
}

func testCookBase(t *testing.T, project []byte, tarSHA string, recs []byte) (*StageCookBase, *fakeArtifacts) {
	t.Helper()
	arts := newFakeArtifacts()
	pv, rv := "01a2660e-b270-75d5-9f4f-8dcb6cfe42b1", "01a26687-e252-7050-a402-71c462a4c509"
	arts.content[pv], arts.content[rv] = project, recs
	ref := func(v string) ContentRef {
		return ContentRef{StoreID: "01a11150-d7de-781a-adcd-78ea342c70e6", ArtifactID: "01a2660e-b270-736b-a448-54ba614311fc", VersionID: v}
	}
	cfg := StageCookBaseConfig{
		ProjectID:  "01a26367-b5b8-7d6e-8804-93bb8521199c",
		Project:    StageCookBaseInput{Ref: ref(pv), SHA256: hexSHA(project), TarSHA256: tarSHA, MaxBytes: 1 << 20},
		Recordings: StageCookBaseInput{Ref: ref(rv), SHA256: hexSHA(recs), MaxBytes: 1 << 20},
	}
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	return &StageCookBase{Root: t.TempDir(), Config: cfg, Artifacts: arts, Timeout: time.Minute}, arts
}

func waitCookBase(t *testing.T, b *StageCookBase) (string, string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if st, reason := b.Ensure(Authority{UserID: "u", OrganizationID: "o"}); st != "running" {
			return st, reason
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("cook base never settled")
	return "", ""
}

func TestStageCookBasePublishesVerifiedInputsAndReuses(t *testing.T) {
	gz, tarSHA := buildTarGz(t, map[string]string{"BistroStagePoC.uproject": "{}", "Content/a.uasset": "x"}, nil)
	recs := buildZip(t, map[string]string{"recordings/A.rec.upipelinecache": "r1", "notes.txt": "skip"})
	b, arts := testCookBase(t, gz, tarSHA, recs)

	if st, reason := waitCookBase(t, b); st != "ready" {
		t.Fatalf("state %s %s", st, reason)
	}
	final := filepath.Join(b.Root, b.Config.ID())
	for _, f := range []string{"manifest.json", "project/BistroStagePoC.uproject", "project/Content/a.uasset", "recordings/A.rec.upipelinecache"} {
		if _, err := os.Stat(filepath.Join(final, f)); err != nil {
			t.Fatalf("missing %s: %v", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(final, "recordings/notes.txt")); err == nil {
		t.Fatal("non-recording member published")
	}
	n := arts.downloads
	if st, _ := b.Ensure(Authority{}); st != "ready" || arts.downloads != n {
		t.Fatalf("published base not reused: %s downloads %d->%d", st, n, arts.downloads)
	}
}

func TestStageCookBaseRejectsDigestMismatchAndRetries(t *testing.T) {
	gz, tarSHA := buildTarGz(t, map[string]string{"BistroStagePoC.uproject": "{}"}, nil)
	recs := buildZip(t, map[string]string{"A.rec.upipelinecache": "r1"})
	b, arts := testCookBase(t, gz, tarSHA, recs)
	arts.content[b.Config.Project.Ref.VersionID] = append([]byte{}, gz[:len(gz)-1]...) // tampered bytes

	st, reason := waitCookBase(t, b)
	if st != "failed" || !strings.Contains(reason, "digest mismatch") {
		t.Fatalf("want digest failure, got %s %q", st, reason)
	}
	entries, _ := os.ReadDir(b.Root)
	if len(entries) != 0 {
		t.Fatalf("partial publish left behind: %v", entries)
	}
	arts.content[b.Config.Project.Ref.VersionID] = gz
	if st, reason := waitCookBase(t, b); st != "ready" {
		t.Fatalf("retry after fix: %s %s", st, reason)
	}
}

func TestStageCookBaseRejectsTarTraversalAndWrongTarDigest(t *testing.T) {
	evil, evilSHA := buildTarGz(t, map[string]string{"../escape": "x", "BistroStagePoC.uproject": "{}"}, nil)
	recs := buildZip(t, map[string]string{"A.rec.upipelinecache": "r1"})
	b, _ := testCookBase(t, evil, evilSHA, recs)
	if st, reason := waitCookBase(t, b); st != "failed" || !strings.Contains(reason, "escapes") {
		t.Fatalf("traversal accepted: %s %q", st, reason)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(b.Root), "escape")); err == nil {
		t.Fatal("file written outside base root")
	}

	link, linkSHA := buildTarGz(t, map[string]string{"BistroStagePoC.uproject": "{}"}, func(tw *tar.Writer) {
		tw.WriteHeader(&tar.Header{Name: "Content", Linkname: "/etc", Typeflag: tar.TypeSymlink})
	})
	b2, _ := testCookBase(t, link, linkSHA, recs)
	if st, _ := waitCookBase(t, b2); st != "failed" {
		t.Fatal("symlink member accepted")
	}

	good, _ := buildTarGz(t, map[string]string{"BistroStagePoC.uproject": "{}"}, nil)
	b3, _ := testCookBase(t, good, strings.Repeat("0", 64), recs)
	if st, reason := waitCookBase(t, b3); st != "failed" || !strings.Contains(reason, "tar digest") {
		t.Fatalf("wrong tar digest accepted: %s %q", st, reason)
	}
}

func TestParseStageCookBaseDisabledAndInvalid(t *testing.T) {
	if b, err := ParseStageCookBase("/x", "", nil); b != nil || err != nil {
		t.Fatal("empty config must disable")
	}
	if _, err := ParseStageCookBase("/x", `{"project_id":"p"}`, nil); err == nil {
		t.Fatal("incomplete config accepted")
	}
}

type authCapturingArtifacts struct {
	*fakeArtifacts
	mu     sync.Mutex
	auths  []Authority
	scopes []string
}

func (a *authCapturingArtifacts) DownloadContent(ctx context.Context, auth Authority, ref ContentRef, p, r string, w io.Writer, max int64) (int64, error) {
	a.mu.Lock()
	a.auths = append(a.auths, auth)
	a.scopes = append(a.scopes, p+"|"+r)
	a.mu.Unlock()
	return a.fakeArtifacts.DownloadContent(ctx, auth, ref, p, r, w, max)
}

func TestStageCookBaseSendsValidRequestIDs(t *testing.T) {
	gz, tarSHA := buildTarGz(t, map[string]string{"BistroStagePoC.uproject": "{}"}, nil)
	recs := buildZip(t, map[string]string{"A.rec.upipelinecache": "r1"})
	b, arts := testCookBase(t, gz, tarSHA, recs)
	capture := &authCapturingArtifacts{fakeArtifacts: arts}
	b.Artifacts = capture
	if st, reason := waitCookBase(t, b); st != "ready" {
		t.Fatalf("state %s %s", st, reason)
	}
	if len(capture.auths) != 2 {
		t.Fatalf("downloads %d", len(capture.auths))
	}
	for _, a := range capture.auths {
		if !validUUID(a.RequestID) || a.UserID != "u" || a.OrganizationID != "o" {
			t.Fatalf("download authority %+v", a)
		}
	}
	for _, scope := range capture.scopes {
		if scope != "|" {
			t.Fatalf("base download must not send a half access scope: %q", scope)
		}
	}
	if capture.auths[0].RequestID == capture.auths[1].RequestID {
		t.Fatal("request IDs reused across downloads")
	}
}

func TestRuntimeErrorDetailIsShortAndSingleLine(t *testing.T) {
	cases := map[string]string{
		`{"detail":{"code":"STAGE_START_FAILED","message":"UE exited\nwith 1"}}`: ": STAGE_START_FAILED UE exited with 1",
		`{"detail":"NVIDIA_VISIBLE_DEVICES=all is forbidden"}`:                   ": NVIDIA_VISIBLE_DEVICES=all is forbidden",
		`not json`: "",
		`{}`:       "",
	}
	for body, want := range cases {
		if got := runtimeErrorDetail(strings.NewReader(body)); got != want {
			t.Errorf("%q: got %q want %q", body, got, want)
		}
	}
	long := `{"detail":{"code":"X","message":"` + strings.Repeat("a", 500) + `"}}`
	if got := runtimeErrorDetail(strings.NewReader(long)); len([]rune(got)) > 250 {
		t.Fatalf("detail not truncated: %d", len(got))
	}
}
