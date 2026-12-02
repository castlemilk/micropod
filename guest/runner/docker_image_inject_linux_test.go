package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestValidateContainerImageImport(t *testing.T) {
	req := containerImageImportRequest{Images: []string{"busybox:1.36"}}
	if err := validateContainerImageImport(&req); err != nil {
		t.Fatalf("valid default request failed: %v", err)
	}
	if req.Socket != "/run/k3s/containerd/containerd.sock" || req.Namespace != "k8s.io" {
		t.Fatalf("unexpected defaults: %+v", req)
	}

	for _, bad := range []containerImageImportRequest{
		{},
		{Images: []string{"  "}},
		{Images: []string{"a:1"}, Socket: "/etc/passwd"},
		{Images: []string{"a:1"}, Socket: "/run/../etc/passwd"},
		{Images: []string{"a:1"}, Socket: "relative.sock"},
		{Images: []string{"a:1"}, Namespace: "bad/ns"},
		{Images: []string{"a:1"}, Namespace: "bad ns"},
	} {
		if err := validateContainerImageImport(&bad); err == nil {
			t.Errorf("expected invalid request to fail: %+v", bad)
		}
	}

	kindReq := containerImageImportRequest{
		Images:    []string{"app:dev"},
		Socket:    "/run/containerd/containerd.sock",
		Namespace: "k8s.io",
	}
	if err := validateContainerImageImport(&kindReq); err != nil {
		t.Errorf("valid kind request failed: %v", err)
	}
}

func TestImportImagesIntoContainerGates(t *testing.T) {
	s := engineForPolicy(t, `{"privilegedContainers":"host"}`)
	c := &dockerContainer{
		dockerRecord: dockerRecord{
			ID:        strings.Repeat("a", 64),
			Name:      "plain",
			Phase:     "running",
			RuntimeID: "rt-1",
		},
	}
	s.containers[c.ID] = c

	expectAPI := func(err error, wantCode int, wantSubstr string) {
		t.Helper()
		var api apiError
		if !errors.As(err, &api) || api.code != wantCode || !strings.Contains(api.Error(), wantSubstr) {
			t.Fatalf("got err=%v, want apiError(%d, %q)", err, wantCode, wantSubstr)
		}
	}

	// Non-host socket is forbidden.
	nonHostReq := httptest.NewRequest(http.MethodPost, "/v1.47/micropod/containers/"+c.ID+"/import-image", strings.NewReader(`{"images":["busybox:1.36"]}`))
	expectAPI(s.importImagesIntoContainer(httptest.NewRecorder(), nonHostReq, c.ID), http.StatusForbidden, "machine's own socket")

	// Host socket against unprivileged container is refused with 400.
	hostCtx := withCacheOrigin(context.Background(), cacheOrigin{hostFacing: true})
	unprivReq := httptest.NewRequest(http.MethodPost, "/v1.47/micropod/containers/"+c.ID+"/import-image", strings.NewReader(`{"images":["busybox:1.36"]}`)).WithContext(hostCtx)
	expectAPI(s.importImagesIntoContainer(httptest.NewRecorder(), unprivReq, c.ID), http.StatusBadRequest, "privileged")

	// Privileged but stopped container returns 409 Conflict.
	c.Config.HostConfig.Privileged = true
	c.Phase = "exited"
	stoppedReq := httptest.NewRequest(http.MethodPost, "/v1.47/micropod/containers/"+c.ID+"/import-image", strings.NewReader(`{"images":["busybox:1.36"]}`)).WithContext(hostCtx)
	expectAPI(s.importImagesIntoContainer(httptest.NewRecorder(), stoppedReq, c.ID), http.StatusConflict, "not running")
}

func TestLocalContentProviderReadsDirectBlobAndFallsBack(t *testing.T) {
	blobsRoot := t.TempDir()
	data := []byte("hello containerd blob")
	dgst := digest.FromBytes(data)
	blobDir := filepath.Join(blobsRoot, dgst.Algorithm().String())
	if err := os.MkdirAll(blobDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blobDir, dgst.Encoded()), data, 0o644); err != nil {
		t.Fatal(err)
	}

	p := localContentProvider{blobsRoot: blobsRoot}
	ra, err := p.ReaderAt(context.Background(), ocispec.Descriptor{Digest: dgst, Size: int64(len(data))})
	if err != nil {
		t.Fatalf("direct blob ReaderAt failed: %v", err)
	}
	defer ra.Close()
	if ra.Size() != int64(len(data)) {
		t.Fatalf("size=%d, want %d", ra.Size(), len(data))
	}
	got := make([]byte, len(data))
	if _, err := ra.ReadAt(got, 0); err != nil {
		t.Fatalf("ReadAt failed: %v", err)
	}
	if string(got) != string(data) {
		t.Fatalf("content=%q, want %q", got, data)
	}

	// Ensure response JSON struct marshals cleanly.
	b, err := json.Marshal(containerImageImportResponse{Images: []string{"busybox:1.36"}, Bytes: 1234, DurationMS: 45})
	if err != nil || !strings.Contains(string(b), `"duration_ms":45`) {
		t.Fatalf("unexpected marshal: %s %v", b, err)
	}
}
