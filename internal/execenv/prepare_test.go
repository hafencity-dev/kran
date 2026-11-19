package execenv

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Preparing a node's container runtime for this kran version ahead of a
// switch (SPEC §6.8): what the staged binary of the new version does
// while the old daemon keeps serving.

func TestPrepareAheadWithoutAContainerRuntime(t *testing.T) {
	te := newTestEnv(t)
	res, err := te.m.prepareAhead(context.Background(), nil, "Docker is not installed on testnode", false)
	if err != nil || res.State != PrepareNone || res.Detail != "Docker is not installed on testnode" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestPrepareAheadOnANodeThatNeverRanContainerJobs(t *testing.T) {
	te := newTestEnv(t)
	dk, dir := scriptedDocker(t)
	forgetImage(te.m)
	res, err := te.m.prepareAhead(context.Background(), dk, "", false)
	if err != nil || res.State != PrepareLazy {
		t.Fatalf("%+v %v", res, err)
	}
	if bs := builds(t, dir); len(bs) != 0 {
		t.Fatalf("a node without any runner image built one ahead: %q", bs)
	}
}

// Asked to build (an operator preparing a node ahead by hand, `kran
// internal prepare-runtime --build`), a node that never ran a container
// job builds the image too, and then finds it.
func TestPrepareAheadBuildsWhenAskedOnANodeThatNeverRanContainerJobs(t *testing.T) {
	te := newTestEnv(t)
	dk, dir := scriptedDocker(t)
	forgetImage(te.m)
	res, err := te.m.prepareAhead(context.Background(), dk, "", true)
	if err != nil || res.State != PrepareBuilt || res.Image != te.m.imageTag() {
		t.Fatalf("%+v %v", res, err)
	}
	if bs := builds(t, dir); len(bs) != 1 {
		t.Fatalf("builds %q", bs)
	}
	forgetImage(te.m)
	res, err = te.m.prepareAhead(context.Background(), dk, "", true)
	if err != nil || res.State != PrepareExists {
		t.Fatalf("second time: %+v %v", res, err)
	}
	if bs := builds(t, dir); len(bs) != 1 {
		t.Fatalf("the image exists, yet it was built again: %q", bs)
	}
}

func TestPrepareAheadBuildsOnceAndThenFindsTheImage(t *testing.T) {
	te := newTestEnv(t)
	dk, dir := scriptedDocker(t)
	forgetImage(te.m)
	// The node ran container jobs with another version.
	os.WriteFile(filepath.Join(dir, "images"), []byte("kran-test-runner:0.0.1\n"), 0o600)
	res, err := te.m.prepareAhead(context.Background(), dk, "", false)
	if err != nil || res.State != PrepareBuilt || res.Image != te.m.imageTag() {
		t.Fatalf("%+v %v", res, err)
	}
	if bs := builds(t, dir); len(bs) != 1 {
		t.Fatalf("builds %q", bs)
	}
	// Again (the image is there now): found, no build.
	forgetImage(te.m)
	res, err = te.m.prepareAhead(context.Background(), dk, "", false)
	if err != nil || res.State != PrepareExists || res.Image != te.m.imageTag() {
		t.Fatalf("second time: %+v %v", res, err)
	}
	if bs := builds(t, dir); len(bs) != 1 {
		t.Fatalf("the image exists, yet it was built again: %q", bs)
	}
}

func TestPrepareAheadFailsWithOneBoundedLine(t *testing.T) {
	te := newTestEnv(t)
	dk, dir := scriptedDocker(t)
	forgetImage(te.m)
	os.WriteFile(filepath.Join(dir, "images"), []byte("kran-test-runner:0.0.1\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "fail1"), []byte(brokenCacheOutput), 0o600)
	os.WriteFile(filepath.Join(dir, "fail2"), []byte(strings.Repeat("x", 4000)+"\nGet \"https://registry.invalid/v2/\": no such host\n"), 0o600)
	res, err := te.m.prepareAhead(context.Background(), dk, "", false)
	if err == nil {
		t.Fatalf("two failed builds: %+v", res)
	}
	if msg := err.Error(); strings.Contains(msg, "\n") || len(msg) > 700 || !strings.Contains(msg, "unknown parent image ID") || !strings.Contains(msg, "no such host") {
		t.Fatalf("not one bounded line with both reasons (%d bytes): %q", len(msg), msg)
	}
	if bs := builds(t, dir); len(bs) != 2 {
		t.Fatalf("builds %q", bs)
	}
}

// For a version that cannot prepare itself (older than this step) the
// node is asked whether that version's image is there.
func TestFindRunnerImageOfAnotherVersion(t *testing.T) {
	te := newTestEnv(t)
	dk, dir := scriptedDocker(t)
	ctx := context.Background()
	if res := te.m.findImage(ctx, nil, "container runtime disabled in config", "0.0.1"); res.State != PrepareNone {
		t.Fatalf("no engine: %+v", res)
	}
	if res := te.m.findImage(ctx, dk, "", "0.0.1"); res.State != PrepareLazy {
		t.Fatalf("a node without any runner image: %+v", res)
	}
	os.WriteFile(filepath.Join(dir, "images"), []byte("kran-test-runner:0.0.2\n"), 0o600)
	if res := te.m.findImage(ctx, dk, "", "0.0.1"); res.State != PrepareMissing || res.Image != "kran-test-runner:0.0.1" {
		t.Fatalf("its image is not there: %+v", res)
	}
	os.WriteFile(filepath.Join(dir, "tags"), []byte("kran-test-runner:0.0.1\n"), 0o600)
	if res := te.m.findImage(ctx, dk, "", "v0.0.1"); res.State != PrepareExists || res.Image != "kran-test-runner:0.0.1" {
		t.Fatalf("its image is there: %+v", res)
	}
	if bs := builds(t, dir); len(bs) != 0 {
		t.Fatalf("finding built something: %q", bs)
	}
}
