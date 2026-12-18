package world

import (
	"errors"
	"github.com/jackc/pgx/v5"
	"strings"
	"testing"
)

func TestReconstructInputs(t *testing.T) {
	r := reconstructRequest{Project: testID(1), Prior: testID(2), Inputs: []string{testID(3)}, Key: "sample"}
	for _, route := range []string{"route_a", "route_b", "route_c", "route_d"} {
		r.Route = route
		if err := r.validate(); err != nil {
			t.Fatal(err)
		}
	}
	r.Route = "route_e"
	if r.validate() == nil {
		t.Fatal("accepted invalid route")
	}
	r.Route = "route_a"
	r.Inputs = append(r.Inputs, r.Inputs[0])
	if r.validate() == nil {
		t.Fatal("accepted duplicate inputs")
	}
	for _, err := range []error{ErrForbidden, ErrNotFound, pgx.ErrNoRows} {
		if !errors.Is(visibleProjectError(err), ErrNotFound) {
			t.Fatal(err)
		}
	}
}
func TestReconstructPublishAudit(t *testing.T) {
	c := reconstructionCandidate{Schema: "1.2"}
	c.Audit.SPZ = true
	c.Audit.Geometry = true
	c.Audit.Materials = true
	c.Audit.UV0 = true
	c.Audit.UV1 = true
	c.Audit.Cameras = true
	for i, name := range []string{"scene.glb", "scene.spz"} {
		c.Files = append(c.Files, reconstructionFile{File: File{ID: testID(i + 1), Path: name, Content: sourceFixture().ManifestRef}, Size: 16, SHA256: strings.Repeat("a", 64)})
	}
	if _, err := c.updates(); err != nil {
		t.Fatal(err)
	}
	c.Files[1].Size = 129 << 20
	if _, err := c.updates(); err != errPackageSize {
		t.Fatal(err)
	}
	c.Files[1].Size = 1
	c.Audit.UV1 = false
	if _, err := c.updates(); err == nil {
		t.Fatal("accepted missing second UV set")
	}
}
