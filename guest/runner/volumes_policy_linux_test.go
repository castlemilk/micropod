package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func boolPtr(b bool) *bool { return &b }

func writeTestVolumesPolicy(t *testing.T, dir string, raw string) string {
	t.Helper()
	p := filepath.Join(dir, "volumes-policy.json")
	if err := os.WriteFile(p, []byte(raw), 0644); err != nil {
		t.Fatalf("write volumes-policy.json: %v", err)
	}
	return p
}

func TestVolumesPolicyRunnerAndProjectMatching(t *testing.T) {
	dir := t.TempDir()
	shareA := filepath.Join(dir, "gamma-1")
	if err := os.MkdirAll(filepath.Join(shareA, "sfh-next", "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(shareA, "other"), 0755); err != nil {
		t.Fatal(err)
	}
	policyPath := writeTestVolumesPolicy(t, dir, `{
		"version": 1,
		"shares": [
			{
				"name": "gamma-1",
				"tag": "mp-vol-gamma-1",
				"hostPath": "`+shareA+`",
				"guestPath": "`+shareA+`",
				"readOnly": false,
				"defaultAccess": "deny",
				"required": false
			}
		],
		"grants": [
			{
				"id": "sfh-datasets",
				"source": "share:gamma-1/sfh-next",
				"target": "/datasets",
				"autoMount": true,
				"readOnly": false,
				"untrustedReadOnly": true,
				"trust": "any",
				"match": {
					"runners": ["dorja-labs/sfh-next"]
				},
				"env": {
					"SFH_DATASETS_DIR": "/datasets"
				}
			}
		]
	}`)

	s := &dockerEngine{
		workspace: filepath.Join(dir, "ws"),
		volumesPolicy: volumesPolicyLoader{
			path:  policyPath,
			share: hostConfigMounted,
			mounted: map[string]mountedExtraShare{
				"gamma-1": {Name: "gamma-1", Tag: "mp-vol-gamma-1", HostPath: shareA, GuestPath: shareA},
			},
		},
	}

	// 1. Live Gamma untrusted GHA runner matches via cuttle.owner trailing segment (dorja-labs_sfh-next).
	untrustedRunner := dockerConfig{
		Image: "alpine",
		Labels: map[string]string{
			"cuttle.owner":            "Gamma-128GB.local:/Users/benebsworth/.cuttlefish/gha-runner-pool/dorja-labs_sfh-next",
			"io.micropod.cache.scope": "cf-sfh-next-02d5540b2b74",
			"io.micropod.cache.trust": "untrusted",
		},
	}
	roots, granted, err := s.applyProjectVolumes(&untrustedRunner, "gha-sfh-1", &cachePlan{Trust: trustUntrusted, Scope: "cf-sfh-next-02d5540b2b74"}, defaultCachePolicy())
	if err != nil {
		t.Fatalf("applyProjectVolumes untrusted runner: %v", err)
	}
	if !slices.Equal(granted, []string{"sfh-datasets"}) {
		t.Fatalf("granted = %v, want [sfh-datasets]", granted)
	}
	wantSrc := filepath.Join(shareA, "sfh-next")
	if roots["/datasets"] != wantSrc {
		t.Fatalf("extraBindRoots[/datasets] = %q, want %q", roots["/datasets"], wantSrc)
	}
	if len(untrustedRunner.HostConfig.Mounts) != 1 || !untrustedRunner.HostConfig.Mounts[0].ReadOnly {
		t.Fatalf("untrusted runner should get read-only autoMount, got %+v", untrustedRunner.HostConfig.Mounts)
	}
	if !slices.Contains(untrustedRunner.Env, "SFH_DATASETS_DIR=/datasets") {
		t.Fatalf("expected env SFH_DATASETS_DIR=/datasets in %v", untrustedRunner.Env)
	}

	// 2. Trusted runner gets read-write autoMount.
	trustedRunner := dockerConfig{
		Image: "alpine",
		Labels: map[string]string{
			"cuttle.owner":            "Gamma-128GB.local:/Users/benebsworth/.cuttlefish/gha-runner-pool/dorja-labs_sfh-next",
			"io.micropod.cache.trust": "trusted",
		},
	}
	_, _, err = s.applyProjectVolumes(&trustedRunner, "gha-sfh-2", &cachePlan{Trust: trustTrusted}, defaultCachePolicy())
	if err != nil {
		t.Fatalf("applyProjectVolumes trusted runner: %v", err)
	}
	if len(trustedRunner.HostConfig.Mounts) != 1 || trustedRunner.HostConfig.Mounts[0].ReadOnly {
		t.Fatalf("trusted runner should get read-write autoMount, got %+v", trustedRunner.HostConfig.Mounts)
	}

	// 3. Different runner (skunkworq/cuttlefish) gets no auto-mount and is refused explicit bind into gamma-1.
	otherRunner := dockerConfig{
		Image: "alpine",
		Labels: map[string]string{
			"cuttle.owner": "Gamma-128GB.local:/Users/benebsworth/.cuttlefish/gha-runner-pool/skunkworq_cuttlefish",
		},
		HostConfig: dockerHost{
			Binds: []string{filepath.Join(shareA, "sfh-next") + ":/steal:ro"},
		},
	}
	_, _, err = s.applyProjectVolumes(&otherRunner, "gha-cf-1", &cachePlan{Trust: trustTrusted}, defaultCachePolicy())
	var apiErr apiError
	if !errors.As(err, &apiErr) || apiErr.code != http.StatusForbidden {
		t.Fatalf("other runner bind should fail 403, got %v", err)
	}

	// 4. Matching untrusted runner asking explicitly for :rw is refused 403; :ro on subpath is allowed; sibling path is refused 403.
	explicitRW := dockerConfig{
		Image: "alpine",
		Labels: map[string]string{
			"io.micropod.runner": "dorja-labs/sfh-next",
		},
		HostConfig: dockerHost{
			Binds: []string{filepath.Join(shareA, "sfh-next", "sub") + ":/x"},
		},
	}
	_, _, err = s.applyProjectVolumes(&explicitRW, "c1", &cachePlan{Trust: trustUntrusted}, defaultCachePolicy())
	if !errors.As(err, &apiErr) || apiErr.code != http.StatusForbidden {
		t.Fatalf("untrusted explicit rw should fail 403, got %v", err)
	}

	explicitRO := dockerConfig{
		Image: "alpine",
		Labels: map[string]string{
			"io.micropod.runner": "dorja-labs/sfh-next",
		},
		HostConfig: dockerHost{
			Binds: []string{filepath.Join(shareA, "sfh-next", "sub") + ":/x:ro"},
		},
	}
	roots, _, err = s.applyProjectVolumes(&explicitRO, "c2", &cachePlan{Trust: trustUntrusted}, defaultCachePolicy())
	if err != nil {
		t.Fatalf("untrusted explicit ro should pass, got %v", err)
	}
	if roots["/x"] != wantSrc {
		t.Fatalf("confinement root = %q, want %q", roots["/x"], wantSrc)
	}

	siblingBind := dockerConfig{
		Image: "alpine",
		Labels: map[string]string{
			"io.micropod.runner": "dorja-labs/sfh-next",
		},
		HostConfig: dockerHost{
			Binds: []string{filepath.Join(shareA, "other") + ":/escape:ro"},
		},
	}
	_, _, err = s.applyProjectVolumes(&siblingBind, "c3", &cachePlan{Trust: trustTrusted}, defaultCachePolicy())
	if !errors.As(err, &apiErr) || apiErr.code != http.StatusForbidden {
		t.Fatalf("sibling subpath bind should fail 403, got %v", err)
	}

	// 5. Opt-out label io.micropod.volumes=off suppresses auto-mount.
	optOut := dockerConfig{
		Image: "alpine",
		Labels: map[string]string{
			"io.micropod.runner":  "dorja-labs/sfh-next",
			"io.micropod.volumes": "off",
		},
	}
	_, granted, err = s.applyProjectVolumes(&optOut, "c4", &cachePlan{Trust: trustTrusted}, defaultCachePolicy())
	if err != nil || len(optOut.HostConfig.Mounts) != 0 || len(granted) != 0 {
		t.Fatalf("opt-out should attach nothing: mounts=%+v granted=%v err=%v", optOut.HostConfig.Mounts, granted, err)
	}
}

func TestVolumesPolicySymlinkEscapeBlockedByExtraBindRoot(t *testing.T) {
	dir := t.TempDir()
	shareA := filepath.Join(dir, "share")
	if err := os.MkdirAll(filepath.Join(shareA, "proj-a"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(shareA, "proj-b"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shareA, "proj-b", "secret.txt"), []byte("top-secret"), 0644); err != nil {
		t.Fatal(err)
	}
	escapeLink := filepath.Join(shareA, "proj-a", "escape")
	if err := os.Symlink("../proj-b", escapeLink); err != nil {
		t.Fatal(err)
	}
	s := &dockerEngine{workspace: filepath.Join(dir, "ws")}
	spec := dockerConfig{
		Image: "alpine",
		HostConfig: dockerHost{
			Mounts: []dockerMount{{Type: "bind", Source: escapeLink, Target: "/x", ReadOnly: true}},
		},
	}
	_, _, _, err := s.openMountsWith(spec, cacheVolumeRules{}, true, mountSockets{
		extraBindRoots: map[string]string{"/x": filepath.Join(shareA, "proj-a")},
	}, "")
	if err == nil {
		t.Fatalf("expected RESOLVE_BENEATH symlink escape out of extraBindRoot to fail, succeeded!")
	}
}

func TestVolumesPolicyFailClosedOnCorruptJSON(t *testing.T) {
	dir := t.TempDir()
	shareA := filepath.Join(dir, "gamma-1")
	if err := os.MkdirAll(shareA, 0755); err != nil {
		t.Fatal(err)
	}
	policyPath := writeTestVolumesPolicy(t, dir, `{corrupt json`)
	s := &dockerEngine{
		volumesPolicy: volumesPolicyLoader{
			path:  policyPath,
			share: hostConfigMounted,
			mounted: map[string]mountedExtraShare{
				"gamma-1": {Name: "gamma-1", Tag: "mp-vol-gamma-1", HostPath: shareA, GuestPath: shareA},
			},
		},
	}
	spec := dockerConfig{
		Image:      "alpine",
		HostConfig: dockerHost{Binds: []string{shareA + ":/x:ro"}},
	}
	_, _, err := s.applyProjectVolumes(&spec, "c", &cachePlan{Trust: trustTrusted}, defaultCachePolicy())
	var apiErr apiError
	if !errors.As(err, &apiErr) || apiErr.code != http.StatusForbidden {
		t.Fatalf("corrupt volumes-policy.json should fail closed with 403, got %v", err)
	}
}

func TestVolumesPolicyNamedVolumeSubpathAndDelegation(t *testing.T) {
	savedStore := volumeStore
	volumeStore = t.TempDir()
	t.Cleanup(func() { volumeStore = savedStore })
	if err := os.MkdirAll(filepath.Join(volumeStore, "volumes"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(volumeStore, "volume-meta"), 0700); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	policyPath := writeTestVolumesPolicy(t, dir, `{
		"version": 1,
		"shares": [],
		"grants": [
			{
				"id": "sfh-vol",
				"source": "volume:shared-data/sfh-next",
				"target": "/data",
				"autoMount": true,
				"untrustedReadOnly": true,
				"match": {
					"projects": ["sfh-next"]
				}
			}
		]
	}`)
	s := &dockerEngine{
		containers: map[string]*dockerContainer{},
		volumesPolicy: volumesPolicyLoader{
			path:  policyPath,
			share: hostConfigMounted,
		},
	}

	ownerSpec := dockerConfig{
		Image: "alpine",
		Labels: map[string]string{
			"io.micropod.cache.scope": "cf-sfh-next-02d5540b2b74",
			"io.micropod.cache.trust": "trusted",
		},
	}
	_, granted, err := s.applyProjectVolumes(&ownerSpec, "owner", &cachePlan{Trust: trustTrusted, Scope: "cf-sfh-next-02d5540b2b74"}, defaultCachePolicy())
	if err != nil {
		t.Fatalf("applyProjectVolumes named volume subpath: %v", err)
	}
	if !slices.Equal(granted, []string{"sfh-vol"}) {
		t.Fatalf("granted = %v, want [sfh-vol]", granted)
	}
	if len(ownerSpec.HostConfig.Mounts) != 1 || ownerSpec.HostConfig.Mounts[0].Type != "volume" || ownerSpec.HostConfig.Mounts[0].Source != "shared-data" || ownerSpec.HostConfig.Mounts[0].subpath() != "sfh-next" {
		t.Fatalf("unexpected volume mount: %+v", ownerSpec.HostConfig.Mounts)
	}

	owner := &dockerContainer{dockerRecord: dockerRecord{ID: "owner-1", Name: "owner", Config: ownerSpec}}
	s.containers[owner.ID] = owner

	// Delegated child binding /data/sub gets volume shared-data with Subpath sfh-next/sub!
	childAllowed := dockerConfig{
		Image:      "alpine",
		HostConfig: dockerHost{Binds: []string{"/data/sub:/work"}},
	}
	if _, err := s.delegatedCreateLocked(owner.ID, &childAllowed); err != nil {
		t.Fatalf("delegated child binding /data/sub should succeed, got %v", err)
	}
	mounts, _ := childAllowed.mounts()
	if len(mounts) != 1 || mounts[0].Type != "volume" || mounts[0].Source != "shared-data" || mounts[0].subpath() != "sfh-next/sub" {
		t.Fatalf("child mount = %+v, want volume shared-data subpath sfh-next/sub", mounts)
	}

	// Delegated child trying to mount the whole shared-data volume directly is REFUSED 403!
	childEscape := dockerConfig{
		Image:      "alpine",
		HostConfig: dockerHost{Binds: []string{"shared-data:/steal"}},
	}
	_, err = s.delegatedCreateLocked(owner.ID, &childEscape)
	var apiErr apiError
	if !errors.As(err, &apiErr) || apiErr.code != http.StatusForbidden {
		t.Fatalf("delegated child mounting whole parent volume should fail 403, got %v", err)
	}
}

func TestVolumePolicyRouteHostOnly(t *testing.T) {
	dir := t.TempDir()
	policyPath := writeTestVolumesPolicy(t, dir, `{
		"version": 1,
		"shares": [
			{"name":"gamma-1","tag":"mp-vol-gamma-1","hostPath":"/Volumes/gamma-1","guestPath":"/Volumes/gamma-1","defaultAccess":"deny"},
			{"name":"gamma-2","tag":"mp-vol-gamma-2","hostPath":"/Volumes/gamma-2","guestPath":"/Volumes/gamma-2","defaultAccess":"deny"}
		],
		"grants": []
	}`)
	s := &dockerEngine{
		volumesPolicy: volumesPolicyLoader{
			path:  policyPath,
			share: hostConfigMounted,
			mounted: map[string]mountedExtraShare{
				"gamma-1": {Name: "gamma-1", Tag: "mp-vol-gamma-1", HostPath: "/Volumes/gamma-1", GuestPath: "/Volumes/gamma-1"},
			},
		},
	}

	// Delegated socket is denied 403.
	req := httptest.NewRequest(http.MethodGet, "/micropod/volumes/policy", nil)
	rec := httptest.NewRecorder()
	handled, err := volumePolicyRoutes(s, rec, req, http.MethodGet, "micropod/volumes/policy")
	var apiErr apiError
	if !handled || !errors.As(err, &apiErr) || apiErr.code != http.StatusForbidden {
		t.Fatalf("non-host socket should fail 403, got handled=%v err=%v", handled, err)
	}

	// Host socket sees mounted vs pending-restart.
	req = req.WithContext(withCacheOrigin(context.Background(), cacheOrigin{hostFacing: true}))
	rec = httptest.NewRecorder()
	handled, err = volumePolicyRoutes(s, rec, req, http.MethodGet, "micropod/volumes/policy")
	if !handled || err != nil || rec.Code != http.StatusOK {
		t.Fatalf("host socket failed: handled=%v code=%d err=%v", handled, rec.Code, err)
	}
	var payload struct {
		Shares []struct {
			Name    string `json:"name"`
			Mounted bool   `json:"mounted"`
			Status  string `json:"status"`
		} `json:"shares"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(payload.Shares) != 2 {
		t.Fatalf("got %d shares, want 2: %+v", len(payload.Shares), payload.Shares)
	}
	if payload.Shares[0].Status != "mounted" || payload.Shares[1].Status != "pending-restart" {
		t.Fatalf("unexpected share statuses: %+v", payload.Shares)
	}
}
