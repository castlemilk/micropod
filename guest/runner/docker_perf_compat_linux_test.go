package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestLoadSpoolAbortsSpoolingForNativeArm64(t *testing.T) {
	old := imageLoadSpoolDir
	imageLoadSpoolDir = filepath.Join(t.TempDir(), "load")
	t.Cleanup(func() { imageLoadSpoolDir = old })

	bigLayer := strings.Repeat("L", 2<<20) // 2 MiB layer payload

	// 1. Native linux/arm64 docker-save archive: sniffer sees config.json first,
	// immediately aborts spooling, deletes temp file, and drops the 2 MiB layer.
	t.Run("native arm64 docker save", func(t *testing.T) {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		armCfg := `{"architecture":"arm64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`
		cfgName := digest.FromString(armCfg).Encoded() + ".json"
		for _, entry := range [][2]string{
			{cfgName, armCfg},
			{"layer0/layer.tar", bigLayer},
			{"manifest.json", `[{"Config":"` + cfgName + `","RepoTags":["app:arm64"],"Layers":["layer0/layer.tar"]}]`},
		} {
			if err := tw.WriteHeader(&tar.Header{Name: entry[0], Mode: 0o644, Size: int64(len(entry[1])), Typeflag: tar.TypeReg}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write([]byte(entry[1])); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}

		spool := newLoadSpool()
		if spool == nil {
			t.Fatal("expected spool")
		}
		defer spool.close()
		spoolPath := spool.f.Name()

		// Stream in 32 KiB chunks as io.TeeReader does.
		raw := buf.Bytes()
		for off := 0; off < len(raw); off += 32 * 1024 {
			end := min(off+32*1024, len(raw))
			if n, err := spool.Write(raw[off:end]); n != end-off || err != nil {
				t.Fatalf("Write: n=%d err=%v", n, err)
			}
		}
		if !spool.nativeSkipped {
			t.Fatal("expected native arm64 archive to abort spooling")
		}
		if spool.f != nil {
			t.Fatal("expected spool file to be closed after native detection")
		}
		if _, err := os.Stat(spoolPath); !os.IsNotExist(err) {
			t.Fatalf("expected spool file to be unlinked immediately, got %v", err)
		}
	})

	// 2. Native linux/arm64 OCI layout with index.json declaring platform.
	t.Run("native arm64 OCI index", func(t *testing.T) {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		idx, _ := json.Marshal(map[string]any{
			"schemaVersion": 2,
			"manifests": []map[string]any{{
				"mediaType": ocispec.MediaTypeImageManifest,
				"digest":    digest.FromString("m"),
				"size":      10,
				"platform":  map[string]string{"os": "linux", "architecture": "arm64"},
			}},
		})
		for _, entry := range [][2]string{
			{"oci-layout", `{"imageLayoutVersion":"1.0.0"}`},
			{"index.json", string(idx)},
			{"blobs/sha256/" + digest.FromString("layer").Encoded(), bigLayer},
		} {
			if err := tw.WriteHeader(&tar.Header{Name: entry[0], Mode: 0o644, Size: int64(len(entry[1])), Typeflag: tar.TypeReg}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write([]byte(entry[1])); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}

		spool := newLoadSpool()
		defer spool.close()
		if _, err := spool.Write(buf.Bytes()); err != nil {
			t.Fatal(err)
		}
		if !spool.nativeSkipped {
			t.Fatal("expected OCI index declaring linux/arm64 to abort spooling")
		}
	})

	// 3. linux/amd64-only archive must keep 100% of bytes for emulated replay.
	t.Run("amd64-only spools in full", func(t *testing.T) {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		amdCfg := `{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`
		cfgName := digest.FromString(amdCfg).Encoded() + ".json"
		for _, entry := range [][2]string{
			{cfgName, amdCfg},
			{"layer0/layer.tar", strings.Repeat("A", 128<<10)},
			{"manifest.json", `[{"Config":"` + cfgName + `","RepoTags":["app:amd64"],"Layers":["layer0/layer.tar"]}]`},
		} {
			if err := tw.WriteHeader(&tar.Header{Name: entry[0], Mode: 0o644, Size: int64(len(entry[1])), Typeflag: tar.TypeReg}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write([]byte(entry[1])); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}

		spool := newLoadSpool()
		defer spool.close()
		if _, err := spool.Write(buf.Bytes()); err != nil {
			t.Fatal(err)
		}
		if spool.nativeSkipped || spool.f == nil {
			t.Fatal("amd64-only archive must remain spooled")
		}
		st, err := spool.f.Stat()
		if err != nil || st.Size() != int64(buf.Len()) {
			t.Fatalf("spooled size=%d want=%d err=%v", st.Size(), buf.Len(), err)
		}
	})

	// 4. Compressed (gzip) archive disables sniffer safely and spools in full.
	t.Run("gzip stream spools in full", func(t *testing.T) {
		var gzBuf bytes.Buffer
		gw := gzip.NewWriter(&gzBuf)
		// Write enough incompressible-ish bytes so compressed output exceeds one 512-byte tar block.
		payload := make([]byte, 4096)
		for i := range payload {
			payload[i] = byte((i*37 + i/13) ^ (i >> 3))
		}
		_, _ = gw.Write(payload)
		_ = gw.Close()

		spool := newLoadSpool()
		defer spool.close()
		if _, err := spool.Write(gzBuf.Bytes()); err != nil {
			t.Fatal(err)
		}
		if spool.nativeSkipped || !spool.sniffer.disabled || spool.f == nil {
			t.Fatalf("gzip stream: skipped=%v disabled=%v f=%v", spool.nativeSkipped, spool.sniffer.disabled, spool.f)
		}
		st, err := spool.f.Stat()
		if err != nil || st.Size() != int64(gzBuf.Len()) {
			t.Fatalf("gzip spooled size=%d want=%d err=%v", st.Size(), gzBuf.Len(), err)
		}
	})
}

func TestCreateForConcurrentAndDuplicateNameProtection(t *testing.T) {
	f := anonymousVolumeFixture(t)
	imageID := healthConfigDigest([]byte("{}"))
	f.s.node.images = volumeTestImages{
		id:   imageID,
		info: `{"imageSpec":{"config":{"Volumes":{"/data":{}}}}}`,
	}

	beforeCount := len(f.s.containers)
	const N = 8
	var wg sync.WaitGroup
	errs := make(chan error, N)
	for i := range N {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			spec := dockerConfig{
				Image:  "alpine:3.20",
				Labels: map[string]string{"io.micropod.cache": "off"},
			}
			_, err := f.s.create(context.Background(), spec, "concurrent-"+string(rune('a'+idx)))
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent create failed: %v", err)
		}
	}
	if len(f.s.containers) != beforeCount+N || len(f.s.creating) != 0 {
		t.Fatalf("containers=%d want=%d creating=%d", len(f.s.containers), beforeCount+N, len(f.s.creating))
	}

	// Duplicate name race: only one of two concurrent creates with the same name succeeds.
	var dupWG sync.WaitGroup
	var okCount, conflictCount int
	var countMu sync.Mutex
	for range 2 {
		dupWG.Add(1)
		go func() {
			defer dupWG.Done()
			spec := dockerConfig{
				Image:  "alpine:3.20",
				Labels: map[string]string{"io.micropod.cache": "off"},
			}
			_, err := f.s.create(context.Background(), spec, "same-name")
			countMu.Lock()
			defer countMu.Unlock()
			if err == nil {
				okCount++
			} else if strings.Contains(err.Error(), "already in use") {
				conflictCount++
			} else {
				t.Errorf("unexpected duplicate create error: %v", err)
			}
		}()
	}
	dupWG.Wait()
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("duplicate create race: ok=%d conflict=%d", okCount, conflictCount)
	}
}

func TestAutoRemoveUsesPreparedRootFSOnlyWhenPopulated(t *testing.T) {
	c := &dockerContainer{dockerRecord: dockerRecord{
		ID:    engineID(),
		Name:  "rm-with-cp",
		Phase: "created",
		Config: dockerConfig{
			HostConfig: dockerHost{AutoRemove: true},
		},
	}}
	if c.retainsRootFS() {
		t.Fatal("AutoRemove must keep retainsRootFS() == false")
	}
	if c.usesPreparedRootFS() {
		t.Fatal("AutoRemove without RootFS must not use prepared rootfs")
	}
	c.RootFS = &dockerRootFS{Parent: "sha256:" + strings.Repeat("a", 64), Ready: true}
	if !c.usesPreparedRootFS() {
		t.Fatal("AutoRemove with pre-start docker cp RootFS must bind it on start")
	}

	// loadDockerRecord accepts a persisted AutoRemove container with a ready RootFS.
	dir := t.TempDir()
	cDir := filepath.Join(dir, c.ID)
	if err := os.Mkdir(cDir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(c.dockerRecord)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cDir, "state"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadDockerRecord(dir, c.ID)
	if err != nil {
		t.Fatalf("loadDockerRecord rejected AutoRemove with RootFS: %v", err)
	}
	if loaded.RootFS == nil || !loaded.usesPreparedRootFS() {
		t.Fatalf("loaded record lost RootFS: %+v", loaded.RootFS)
	}

	// An exited AutoRemove container still rejects archive access with 501.
	exited := &dockerContainer{dockerRecord: dockerRecord{
		ID:    engineID(),
		Phase: "exited",
		Config: dockerConfig{
			HostConfig: dockerHost{AutoRemove: true},
		},
	}}
	s := &dockerEngine{}
	_, _, err = s.pinArchive(context.Background(), exited, "/etc/hosts2", true)
	var api apiError
	if err == nil || !strings.Contains(err.Error(), "exited") || !os.IsNotExist(err) && api.code == 0 {
		// Check 501 status code via type assertion.
		if p, ok := err.(apiError); !ok || p.code != http.StatusNotImplemented {
			t.Fatalf("exited AutoRemove archive: got %v, want 501", err)
		}
	}
}

func TestMountModesAndNamedVolumeNoCopy(t *testing.T) {
	useVolumeStore(t)

	// VolumeOptions.NoCopy sets dockerMount.NoCopy while keeping VolumeOptions nil.
	spec, err := parseDockerConfig([]byte(`{"Image":"alpine","HostConfig":{"Mounts":[{"Type":"volume","Source":"nv","Target":"/data","VolumeOptions":{"NoCopy":true}}]}}`))
	if err != nil {
		t.Fatalf("parse NoCopy mount: %v", err)
	}
	if spec.HostConfig.Mounts[0].VolumeOptions != nil || !spec.HostConfig.Mounts[0].NoCopy {
		t.Fatalf("NoCopy mount: %+v", spec.HostConfig.Mounts[0])
	}

	// Binds support macOS consistency hints and :nocopy on volumes, while still rejecting :rshared and :ro,z.
	for _, tc := range []struct {
		bind   string
		ok     bool
		ro     bool
		noCopy bool
	}{
		{"/ws/app:/app:cached", true, false, false},
		{"/ws/app:/app:ro,delegated", true, true, false},
		{"/ws/app:/app:consistent,rprivate", true, false, false},
		{"myvol:/data:nocopy", true, false, true},
		{"myvol:/data:rw,nocopy", true, false, true},
		{"/ws/app:/app:nocopy", false, false, false}, // nocopy is volume-only
		{"/ws/app:/app:ro,z", false, false, false},   // SELinux relabel still rejected
		{"/ws/app:/app:rshared", false, false, false},
	} {
		mounts, err := (dockerConfig{HostConfig: dockerHost{Binds: []string{tc.bind}}}).mounts()
		if (err == nil) != tc.ok {
			t.Errorf("bind %q: err=%v want ok=%v", tc.bind, err, tc.ok)
			continue
		}
		if tc.ok && (mounts[0].ReadOnly != tc.ro || mounts[0].NoCopy != tc.noCopy) {
			t.Errorf("bind %q: got ro=%v noCopy=%v want ro=%v noCopy=%v", tc.bind, mounts[0].ReadOnly, mounts[0].NoCopy, tc.ro, tc.noCopy)
		}
	}

	// Empty named volume with NoCopy: true must NOT attempt image mount during copyUpVolumes.
	if err := ensureVolume("nv-nocopy", nil); err != nil {
		t.Fatal(err)
	}
	c := &dockerContainer{dockerRecord: dockerRecord{
		ID:      engineID(),
		Phase:   "created",
		ImageID: "sha256:" + strings.Repeat("0", 64), // unmountable image
		Config: dockerConfig{
			HostConfig: dockerHost{
				Mounts: []dockerMount{{Type: "volume", Source: "nv-nocopy", Target: "/data", NoCopy: true}},
			},
		},
	}}
	s := &dockerEngine{containers: map[string]*dockerContainer{c.ID: c}}
	t.Cleanup(func() { copyUpLocks.Delete(c.ID) })
	if err := s.copyUpVolumes(c); err != nil || !c.VolumesFilled {
		t.Fatalf("NoCopy named volume attempted image mount: filled=%v err=%v", c.VolumesFilled, err)
	}
}
