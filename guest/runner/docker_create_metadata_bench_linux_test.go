package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// Exercise the real create path through image resolution, config and port
// processing. A fixed name conflict stops before disk writes or any start.
// Only the image config entry is cold in the cold case. Both use fake CRI.
func BenchmarkDockerCreateImageMetadata(b *testing.B) {
	for _, mode := range []string{"cold", "warm"} {
		b.Run(mode, func(b *testing.B) {
			benchmarkDockerCreateImageMetadata(b, mode)
		})
	}
}

func benchmarkDockerCreateImageMetadata(b *testing.B, mode string) {
	const name = "metadata-bench"
	const image = "postgres:17"
	layer := `"sha256:` + strings.Repeat("a", 64) + `"`
	info := `{"imageSpec":{"architecture":"arm64","os":"linux","rootfs":{"type":"layers","diff_ids":[` +
		strings.Repeat(layer+",", 11) + layer +
		`]},"config":{"Entrypoint":["docker-entrypoint.sh"],"Cmd":["postgres"],"Env":["PATH=/usr/bin","PGDATA=/var/lib/postgresql/data"],"Labels":{"org.opencontainers.image.title":"postgres"},"ExposedPorts":{"5432/tcp":{}},"Volumes":{"/var/lib/postgresql/data":{}}}}}`
	id := healthConfigDigest([]byte(info))
	owner := &dockerContainer{dockerRecord: dockerRecord{ID: strings.Repeat("b", 64), Name: name, Phase: "created"}}
	s := &dockerEngine{
		node:         node{images: volumeTestImages{id: id, info: info}, imageStore: dockerHealthTestImageStore{}},
		containers:   map[string]*dockerContainer{owner.ID: owner},
		healthImages: dockerImageHealthCache{byID: map[string]dockerImageHealth{id: {}}},
	}
	spec := dockerConfig{Image: image, Labels: map[string]string{"io.micropod.cache": "off"}}
	ctx := context.Background()
	create := func() {
		_, err := s.create(ctx, spec, name)
		if e, ok := err.(apiError); !ok || e.code != http.StatusConflict || !strings.Contains(e.message, owner.ID) {
			b.Fatalf("expected name conflict, got %v", err)
		}
	}
	create()
	b.ReportAllocs()
	for b.Loop() {
		if mode == "cold" {
			s.imageConfigs.configs.Delete(id)
			s.imageConfigs.count.Store(0)
		}
		create()
	}
}
