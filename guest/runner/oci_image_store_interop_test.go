package main

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

func buildTestMultiPlatformIndex(t *testing.T, store *OCIContentImageStore, tag string) (indexDigest string, armDigest string, amdDigest string) {
	t.Helper()

	publishPlatform := func(arch string) OCIDescriptor {
		cfg := []byte(fmt.Sprintf(`{"architecture":"%s","os":"linux"}`, arch))
		layer := []byte("layer-payload-" + arch)
		sbom := []byte(`{"spdxVersion":"SPDX-2.3","name":"app-` + arch + `"}`)
		prov := []byte(`{"_type":"https://in-toto.io/Statement/v1","predicateType":"https://slsa.dev/provenance/v1"}`)

		blobs := map[string][]byte{
			sha256Digest(cfg):   cfg,
			sha256Digest(layer): layer,
			sha256Digest(sbom):  sbom,
			sha256Digest(prov):  prov,
		}
		man := OCIImageManifest{
			SchemaVersion: 2,
			MediaType:     "application/vnd.oci.image.manifest.v1+json",
			Config:        OCIDescriptor{MediaType: "application/vnd.oci.image.config.v1+json", Digest: sha256Digest(cfg), Size: int64(len(cfg))},
			Layers:        []OCIDescriptor{{MediaType: "application/vnd.oci.image.layer.v1.tar+gzip", Digest: sha256Digest(layer), Size: int64(len(layer))}},
			Attestations: []OCIDescriptor{
				{MediaType: "application/spdx+json", Digest: sha256Digest(sbom), Size: int64(len(sbom))},
				{MediaType: "application/vnd.in-toto+json", Digest: sha256Digest(prov), Size: int64(len(prov))},
			},
		}
		desc, err := store.PublishManifestAtomically("", man, blobs, StageFaultNone)
		if err != nil {
			t.Fatalf("publish %s manifest: %v", arch, err)
		}
		desc.Platform = &OCIPlatform{OS: "linux", Architecture: arch}
		return desc
	}

	armDesc := publishPlatform("arm64")
	amdDesc := publishPlatform("amd64")
	idx := OCIImageIndex{
		SchemaVersion: 2,
		MediaType:     "application/vnd.oci.image.index.v1+json",
		Manifests:     []OCIDescriptor{armDesc, amdDesc},
	}
	idxDesc, err := store.PublishIndexAtomically(tag, idx)
	if err != nil {
		t.Fatalf("PublishIndexAtomically: %v", err)
	}
	return idxDesc.Digest, armDesc.Digest, amdDesc.Digest
}

func TestOCIImageStoreMultiPlatformAttestationsArchiveAndDigestPinning(t *testing.T) {
	matrix := DefaultImageStoreOwnershipMatrix()
	if len(matrix) != 4 {
		t.Fatalf("ownership matrix rows = %d, want 4", len(matrix))
	}
	for _, row := range matrix {
		if row.CrossNamespaceACL != "deny-implicit-sharing" {
			t.Fatalf("unexpected ACL on %s: %q", row.Engine, row.CrossNamespaceACL)
		}
	}

	buildStore := NewOCIContentImageStore(matrix[1]) // hvf-docker (moby)
	idxDigest, armDigest, amdDigest := buildTestMultiPlatformIndex(t, buildStore, "app:v1")

	// Resolve arm64 & amd64 independently and verify both SBOM & provenance survive.
	armMan, armMatched, armAtt, err := buildStore.ResolveByDigestAndPlatform(idxDigest, "linux", "arm64")
	if err != nil || armMatched.Digest != armDigest || len(armMan.Layers) != 1 || len(armAtt) != 2 {
		t.Fatalf("arm64 resolve failed: matched=%+v att=%d err=%v", armMatched, len(armAtt), err)
	}
	_, amdMatched, amdAtt, err := buildStore.ResolveByDigestAndPlatform(idxDigest, "linux", "amd64")
	if err != nil || amdMatched.Digest != amdDigest || len(amdAtt) != 2 {
		t.Fatalf("amd64 resolve failed: matched=%+v att=%d err=%v", amdMatched, len(amdAtt), err)
	}

	// OCI archive export -> import into a fresh runtime store preserves multi-platform index & attestations.
	archive := filepath.Join(t.TempDir(), "app-multiarch.oci.tar")
	if err := buildStore.ExportOCIArchive(idxDigest, archive); err != nil {
		t.Fatalf("ExportOCIArchive: %v", err)
	}
	runStore := NewOCIContentImageStore(matrix[2]) // k8s.io
	importedDigest, err := runStore.ImportOCIArchive(archive, "app:v1")
	if err != nil || importedDigest != idxDigest {
		t.Fatalf("ImportOCIArchive: digest=%s want=%s err=%v", importedDigest, idxDigest, err)
	}

	// Stale tag update CANNOT substitute for a validated immutable digest lookup.
	v2IdxDigest, _, _ := buildTestMultiPlatformIndex(t, runStore, "app:v1")
	_ = v2IdxDigest
	_, resolvedArm, resolvedAtt, err := runStore.ResolveByDigestAndPlatform(idxDigest, "linux", "arm64")
	if err != nil || resolvedArm.Digest != armDigest || len(resolvedAtt) != 2 {
		t.Fatalf("immutable digest resolution failed after tag update: %+v err=%v", resolvedArm, err)
	}
}

func TestOCIImageStoreAtomicFaultsConcurrentGCAndResumableMigration(t *testing.T) {
	matrix := DefaultImageStoreOwnershipMatrix()
	appleStore := NewOCIContentImageStore(matrix[0]) // apple-oci
	hvfStore := NewOCIContentImageStore(matrix[1])   // hvf-docker

	// 1. Disk-full, corruption, and interrupted staging must NEVER publish an incomplete image.
	cfg := []byte(`{"architecture":"arm64","os":"linux"}`)
	layer := []byte("important-layer")
	blobs := map[string][]byte{sha256Digest(cfg): cfg, sha256Digest(layer): layer}
	man := OCIImageManifest{
		SchemaVersion: 2,
		MediaType:     "application/vnd.oci.image.manifest.v1+json",
		Config:        OCIDescriptor{MediaType: "application/vnd.oci.image.config.v1+json", Digest: sha256Digest(cfg), Size: int64(len(cfg))},
		Layers:        []OCIDescriptor{{MediaType: "application/vnd.oci.image.layer.v1.tar+gzip", Digest: sha256Digest(layer), Size: int64(len(layer))}},
	}
	for _, fault := range []StageFaultMode{StageFaultDiskFull, StageFaultCorruption, StageFaultInterrupted} {
		if _, err := hvfStore.PublishManifestAtomically("broken:"+string(fault), man, blobs, fault); err == nil {
			t.Fatalf("fault %s unexpectedly published manifest", fault)
		}
		if _, err := hvfStore.ResolveTag("broken:" + string(fault)); err == nil {
			t.Fatalf("fault %s leaked tag into store", fault)
		}
	}

	// 2. Concurrent import, tag replacement, deletion, and pruning retain lease-pinned images!
	rootDigest, _, _ := buildTestMultiPlatformIndex(t, appleStore, "svc:live")
	appleStore.PinLease("active-snapshot-lease", rootDigest)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tag := fmt.Sprintf("ephemeral:%d", id)
			_, _, _ = buildTestMultiPlatformIndex(t, appleStore, tag)
			if id%2 == 0 {
				appleStore.DeleteTag(tag)
			}
			_, _ = appleStore.PruneUnreferenced()
		}(i)
	}
	wg.Wait()

	// Remove the tag on svc:live while lease is STILL held -> prune MUST retain all blobs!
	appleStore.DeleteTag("svc:live")
	appleStore.PruneUnreferenced()
	if _, _, _, err := appleStore.ResolveByDigestAndPlatform(rootDigest, "linux", "arm64"); err != nil {
		t.Fatalf("prune deleted lease-pinned live parent/output: %v", err)
	}

	// 3. Resumable checksum-verified migration from Apple store -> HVF store preserves Apple store intact.
	cp1, err := MigrateImageResumable(appleStore, hvfStore, "svc:migrated", rootDigest, nil, 3)
	if err == nil || cp1.VerifiedComplete || len(cp1.TransferredBlobs) != 3 {
		t.Fatalf("expected interrupted checkpoint at 3 blobs, got cp=%+v err=%v", cp1, err)
	}
	cp2, err := MigrateImageResumable(appleStore, hvfStore, "svc:migrated", rootDigest, &cp1, 0)
	if err != nil || !cp2.VerifiedComplete || !cp2.SourcePreserved {
		t.Fatalf("resumed migration failed: cp=%+v err=%v", cp2, err)
	}
	// Verify migrated image runs by digest AND original Apple store was NEVER deleted.
	if _, _, _, err := hvfStore.ResolveByDigestAndPlatform(rootDigest, "linux", "arm64"); err != nil {
		t.Fatalf("migrated digest missing in destination: %v", err)
	}
	if _, _, _, err := appleStore.ResolveByDigestAndPlatform(rootDigest, "linux", "arm64"); err != nil {
		t.Fatalf("migration implicitly deleted original store: %v", err)
	}

	// Release lease and verify GC reclaims space and updates separate allocation metrics.
	appleStore.UnpinLease("active-snapshot-lease")
	for i := 0; i < 8; i++ {
		appleStore.DeleteTag(fmt.Sprintf("ephemeral:%d", i))
	}
	removed, reclaimed := appleStore.PruneUnreferenced()
	if removed == 0 || reclaimed == 0 {
		t.Fatalf("expected GC reclaim after lease release, got removed=%d reclaimed=%d", removed, reclaimed)
	}
	m := hvfStore.Metrics()
	if m.PhysicalBytes == 0 || m.CloneCostNs == 0 {
		t.Fatalf("expected separate physical & migration clone cost accounting: %+v", m)
	}
}
