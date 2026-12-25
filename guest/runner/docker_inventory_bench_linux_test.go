package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	images "github.com/containerd/containerd/api/services/images/v1"
	"github.com/containerd/containerd/api/types"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/grpc"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type inventoryBenchCatalog struct {
	imageMetadataClient
	rows  []*images.Image
	lists atomic.Int64
}

func (c *inventoryBenchCatalog) List(context.Context, *images.ListImagesRequest, ...grpc.CallOption) (*images.ListImagesResponse, error) {
	c.lists.Add(1)
	return &images.ListImagesResponse{Images: c.rows}, nil
}

// Warm in-memory stores isolate the CPU and allocations of the guest handlers.
// The counts capture backend calls without assuming a particular RPC latency.
// This file can also run unchanged on the parent revision for comparison.
func BenchmarkDockerInventory(b *testing.B) {
	for _, count := range []int{8, 128} {
		for _, route := range []string{"containers", "images"} {
			b.Run(fmt.Sprintf("%s/%d", route, count), func(b *testing.B) {
				benchmarkInventoryRoute(b, route, count)
			})
		}
	}
}

func benchmarkInventoryRoute(b *testing.B, route string, count int) {
	runtime := &dfCRI{}
	catalog := &inventoryBenchCatalog{}
	store := &dfContent{layers: map[string]int64{}}
	s := &dockerEngine{
		node:       node{images: runtime, imageStore: catalog, content: store, imageUsage: &dfSnapshots{}},
		containers: map[string]*dockerContainer{},
	}
	for i := range count {
		tag := fmt.Sprintf("docker.io/library/worker:%d", i)
		id := digest.FromString(tag).String()
		chain := digest.FromString("chain-" + tag).String()
		target := &types.Descriptor{
			Digest:    digest.FromString("manifest-" + tag).String(),
			MediaType: ocispec.MediaTypeImageManifest,
			Size:      512,
		}
		runtime.list = append(runtime.list, &cri.Image{Id: id, RepoTags: []string{tag}})
		catalog.rows = append(catalog.rows, &images.Image{Name: id, Target: target, Labels: map[string]string{criManagedImage: "managed"}}, &images.Image{Name: tag, Target: target})
		s.imageConfigs.store(id, dockerImageConfig{chains: []string{chain}})
		s.layerSizes.put(s.imageLock.dropGeneration(), chain, 4096)
		s.imageBlobDigests.put(0, target, []string{target.Digest, id})
		store.layers[target.Digest], store.layers[id] = 512, 256
	}
	s.containers[jobF] = &dockerContainer{dockerRecord: dockerRecord{
		ID: jobF, ImageID: runtime.list[0].Id, Name: "worker", Phase: "exited",
	}}
	ctx := onSocket(jobF)
	want := map[string]bool{"container": true}
	req := httptest.NewRequest(http.MethodGet, "/v1.47/images/json", nil).WithContext(ctx)
	var infos int64
	b.ReportAllocs()
	for b.Loop() {
		if route == "containers" {
			report, err := s.computeSystemDiskUsage(ctx, jobF, true, want)
			if err != nil || len(report.Containers) != 1 || report.Containers[0].SizeRootFs != 4096 {
				b.Fatalf("container report = %+v, err = %v", report, err)
			}
			infos += int64(len(store.infos))
			store.infos = store.infos[:0]
		} else {
			w := httptest.NewRecorder()
			if err := s.images(w, req, "json"); err != nil || w.Code != http.StatusOK || w.Body.Len() <= 3 {
				b.Fatalf("image list = %d, err = %v", w.Code, err)
			}
		}
	}
	b.ReportMetric(float64(catalog.lists.Load())/float64(b.N), "catalog-lists/op")
	b.ReportMetric(float64(infos)/float64(b.N), "blob-infos/op")
}
