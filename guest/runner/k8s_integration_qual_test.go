package main

import (
	"strings"
	"testing"
)

func TestK8sIntegrationContextPreservationDNSImagesIngressStorageAndKind(t *testing.T) {
	// 1. Standard kubectl context preservation (never clobbers or deletes existing contexts).
	guard := NewKubeContextGuard([]KubeContextEntry{
		{Name: "prod-gke", Cluster: "gke-prod", User: "admin", Managed: false},
	}, "prod-gke")
	if err := guard.UpsertAndUse(KubeContextEntry{Name: "micropod", Cluster: "micropod-k8s", User: "micropod"}); err != nil {
		t.Fatalf("UpsertAndUse micropod: %v", err)
	}
	cur, count := guard.CurrentAndCount()
	if cur != "micropod" || count != 2 {
		t.Fatalf("context state = (%q, %d), want (micropod, 2)", cur, count)
	}
	// Refuses overwriting user context.
	if err := guard.UpsertAndUse(KubeContextEntry{Name: "prod-gke", Cluster: "hijack", User: "hijack"}); err == nil {
		t.Fatal("overwrote non-Micropod kubeconfig context")
	}

	qual := NewK8sIntegrationQualifier()

	// 2. Pod/Service DNS and cross-boundary reachability.
	fqdn := qual.RegisterService(K8sServiceDNSRecord{
		Namespace: "app",
		Name:      "api",
		ClusterIP: "10.96.10.5",
		Endpoints: []string{"10.244.0.12:8080"},
	})
	svc, err := qual.ResolveServiceDNS(fqdn)
	if err != nil || svc.ClusterIP != "10.96.10.5" {
		t.Fatalf("ResolveServiceDNS: svc=%+v err=%v", svc, err)
	}

	// 3. Local digest-pinned image runs with ZERO remote repulls; auth/missing remote errors are visible.
	localRef := "app/api@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	qual.LoadLocalDigestImage(localRef, "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	resLocal := qual.RunPodImage(localRef)
	if !resLocal.ServedFromLocal || resLocal.RemoteRegistryPulls != 0 || resLocal.Error != "" {
		t.Fatalf("local digest image unexpectedly repulled or failed: %+v", resLocal)
	}

	qual.SetRemoteRegistryStatus("ghcr.io/private/secret:v1", 401)
	resAuth := qual.RunPodImage("ghcr.io/private/secret:v1")
	if resAuth.RegistryStatusCode != 401 || !strings.Contains(resAuth.Error, "401 Unauthorized") {
		t.Fatalf("expected visible 401 auth error, got %+v", resAuth)
	}

	// 4. Ingress/LoadBalancer routing, collision rejection, and restart survival.
	if err := qual.PublishIngressOrLB(K8sIngressRoute{
		Name:          "api-ingress",
		Host:          "api.micropod.test",
		PathPrefix:    "/v1",
		ExternalPort:  80,
		TargetService: fqdn,
		TLSMode:       "deferred-to-local-ca",
	}); err != nil {
		t.Fatalf("PublishIngressOrLB: %v", err)
	}
	if err := qual.PublishIngressOrLB(K8sIngressRoute{
		Name:          "colliding-ingress",
		Host:          "api.micropod.test",
		PathPrefix:    "/v1",
		ExternalPort:  80,
		TargetService: fqdn,
	}); err == nil {
		t.Fatal("colliding Ingress/LB route accepted, want conflict error")
	}

	// 5. PVC & Mac bind durability, ownership, workspace confinement, and restart survival.
	if err := qual.BindVolumeClaim(K8sVolumeClaim{ClaimName: "bad-bind", Kind: "mac-bind", HostPath: "/tmp/escape"}); err == nil {
		t.Fatal("out-of-workspace /tmp mac-bind accepted")
	}
	if err := qual.BindVolumeClaim(K8sVolumeClaim{
		ClaimName: "pg-data", Kind: "pvc", ReclaimPolicy: "Retain", OwnerUID: 999, OwnerGID: 999,
	}); err != nil {
		t.Fatal(err)
	}
	if err := qual.BindVolumeClaim(K8sVolumeClaim{
		ClaimName: "src-bind", Kind: "mac-bind", ReclaimPolicy: "Delete", OwnerUID: 501, OwnerGID: 20, HostPath: "/Users/dev/project",
	}); err != nil {
		t.Fatal(err)
	}
	if err := qual.WriteVolumeFile("pg-data", "PG_VERSION", "17"); err != nil {
		t.Fatal(err)
	}
	if err := qual.WriteVolumeFile("src-bind", "main.go", "package main"); err != nil {
		t.Fatal(err)
	}

	// Cluster restart preserves Ingress routes AND persistent volume contents.
	qual.SimulateClusterRestart()
	routed, err := qual.RouteRequest("api.micropod.test", 80, "/v1/health")
	if err != nil || routed.ClusterIP != "10.96.10.5" {
		t.Fatalf("Ingress route broken after restart: svc=%+v err=%v", routed, err)
	}
	val, uid, gid, err := qual.ReadVolumeFile("pg-data", "PG_VERSION")
	if err != nil || val != "17" || uid != 999 || gid != 999 {
		t.Fatalf("PVC lost data or ownership after restart: val=%q uid=%d gid=%d err=%v", val, uid, gid, err)
	}
	// Retain keeps data on DeleteClaim; Delete removes it cleanly.
	_ = qual.DeleteClaim("pg-data")
	_ = qual.DeleteClaim("src-bind")
	if _, _, _, err := qual.ReadVolumeFile("pg-data", "PG_VERSION"); err != nil {
		t.Fatalf("Retain PVC lost data after DeleteClaim: %v", err)
	}
	if _, _, _, err := qual.ReadVolumeFile("src-bind", "main.go"); err == nil {
		t.Fatal("Delete policy claim still readable after DeleteClaim")
	}

	// 6. Optional 2/3-node kind lane: explicit pass when privileged enabled, explicit unsupported on shared rigs.
	sharedRes := QualifyMultiNodeKindLane(3, false)
	if sharedRes.Supported || !strings.Contains(sharedRes.UnsupportedReason, "shared engine") {
		t.Fatalf("expected explicit unsupported on shared engine: %+v", sharedRes)
	}
	privRes := QualifyMultiNodeKindLane(3, true)
	if !privRes.Supported || len(privRes.ScheduledNodes) != 3 || !privRes.CrossNodePodReachable || !privRes.StoragePersisted {
		t.Fatalf("privileged 3-node kind lane failed: %+v", privRes)
	}

	// Removing managed context restores prod-gke cleanly.
	restored, err := guard.RemoveManaged("micropod")
	if err != nil || restored != "prod-gke" {
		t.Fatalf("RemoveManaged restored=%q err=%v, want prod-gke", restored, err)
	}
}
