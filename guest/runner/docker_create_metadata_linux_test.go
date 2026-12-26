package main

import (
	"context"
	"maps"
	"slices"
	"testing"

	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestImageConfigForCreateRequiresCurrentStatus(t *testing.T) {
	s := &dockerEngine{}
	id := healthConfigDigest([]byte("{}"))
	const info = `{"imageSpec":{"architecture":"arm64","config":{"Entrypoint":["init"],"Cmd":["run"],"Env":["A=1"],"ExposedPorts":{"80":{},"bad":{}},"Volumes":{"/z/":{},"/a":{},"relative":{}}}}}`
	img := &cri.ImageStatusResponse{Image: &cri.Image{Id: id}, Info: map[string]string{"info": info}}
	// Listing data alone does not include verified create defaults.
	s.imageConfigs.store(id, dockerImageConfig{hasConfig: true, env: []string{"OTHER=1"}})
	cold, store := s.imageConfigForCreate(img)
	if !store || cold.create == nil || cold.platform.OS != "linux" || cold.platform.Architecture != "arm64" ||
		!slices.Equal(cold.entrypoint, []string{"init"}) || !slices.Equal(cold.cmd, []string{"run"}) ||
		!slices.Equal(cold.env, []string{"A=1"}) || !slices.Equal(cold.create.ports, []string{"80/tcp"}) ||
		!slices.Equal(cold.create.volumes, []string{"/a", "/z"}) {
		t.Fatalf("cold config %+v, store %v", cold, store)
	}
	s.imageConfigs.store(id, cold)
	if warm, store := s.imageConfigForCreate(img); store || warm.create != cold.create {
		t.Fatal("identical status did not reuse the image defaults")
	}
	for _, other := range []string{healthConfigDigest([]byte("other")), "short"} {
		if other == "short" {
			s.imageConfigs.store(other, cold)
		}
		img.Image.Id = other
		if next, store := s.imageConfigForCreate(img); !store || next.create == cold.create {
			t.Fatalf("reused defaults for %q", other)
		}
	}
	img.Image.Id = id
	img.Info["info"] = `{"imageSpec":{"config":{"Env":["A=2"]}}}`
	if next, store := s.imageConfigForCreate(img); !store || !slices.Equal(next.env, []string{"A=2"}) || len(next.create.volumes) != 0 {
		t.Fatal("changed status inherited old defaults")
	}
	for _, raw := range []string{"", "{", `{"imageSpec":{"architecture":"s390x","config":{"Env":42}}}`} {
		img.Info["info"] = raw
		got, store := s.imageConfigForCreate(img)
		if store || got.create != nil || len(got.env) != 0 {
			t.Fatalf("missing or invalid status reused image defaults: %q", raw)
		}
		if p, ok := imagePlatform(img); ok && got.platform.Architecture != p.Architecture {
			t.Fatal("malformed config masked a foreign platform")
		}
	}
}

func TestDockerCreateCachedImageDefaultsStayPerContainer(t *testing.T) {
	f := anonymousVolumeFixture(t)
	id := healthConfigDigest([]byte("{}"))
	f.s.node.images = volumeTestImages{id: id, info: `{"imageSpec":{"config":{"Env":["A=1"],"ExposedPorts":{"80":{}},"Volumes":{"/data":{}}}}}`}
	create := func(name, port string) *dockerContainer {
		t.Helper()
		spec := dockerConfig{Image: "alpine:3.23", Labels: map[string]string{"io.micropod.cache": "off"},
			ExposedPorts: map[string]struct{}{port: {}}}
		c, err := f.s.create(withRequestFamily(context.Background(), name), spec, name)
		if err != nil {
			t.Fatal(err)
		}
		if len(spec.ExposedPorts) != 1 || !maps.Equal(c.Config.ExposedPorts, map[string]struct{}{port: {}, "80/tcp": {}}) ||
			!slices.Equal(c.ImageEnv, []string{"A=1"}) || len(c.Config.AnonymousVolumes) != 1 || c.Config.Labels[familyLabel] != name {
			t.Fatalf("wrong image or request defaults for %s", name)
		}
		return c
	}
	first := create("job-1", "9000/tcp")
	second := create("job-2", "9001/tcp")
	if &first.ImageEnv[0] == &second.ImageEnv[0] || first.Config.AnonymousVolumes[0] == second.Config.AnonymousVolumes[0] {
		t.Fatal("warm create shared mutable state with the first container")
	}
}
