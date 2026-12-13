package main

import (
	"errors"
	"testing"
)

func fullHostCapabilities() HostKernelCapabilities {
	return HostKernelCapabilities{
		Seccomp:        true,
		AppArmor:       false,
		SELinux:        false,
		IDMappedMounts: true,
		TimeNamespace:  true,
		CgroupV2:       true,
		DelegatedCGs:   []string{"cpu", "memory", "pids", "io"},
		CRIU:           false,
		RootlessKit:    true,
	}
}

func TestRuntimeContractsMountsSecurityAndNoSilentDowngrades(t *testing.T) {
	caps := fullHostCapabilities()

	valid := RuntimeWorkloadContract{
		Owner:                "job-a",
		DomainID:             "vm-a",
		SharedEngine:         true,
		AllowedHookDirs:      []string{"/usr/libexec/micropod/hooks"},
		AllowedWritableRoots: []string{"/workspace/job-a"},
		Namespaces:           DefaultIsolatedNamespaces(),
		Mounts: []RuntimeMountSpec{
			{Type: "bind", Source: "/workspace/job-a/src", Destination: "/src", Propagation: "rprivate", IDMapped: true},
			{Type: "tmpfs", Destination: "/tmp", TmpfsSize: 64 << 20, TmpfsMode: 0o1777, NoExec: true, NoSUID: true, NoDev: true},
		},
		Security: RuntimeSecuritySpec{
			NoNewPrivileges: true,
			SeccompProfile:  "default",
			CapDrop:         []string{"ALL"},
			CapAdd:          []string{"CAP_NET_BIND_SERVICE"},
			Sysctls:         map[string]string{"net.core.somaxconn": "1024", "kernel.shmmax": "67108864"},
			Hooks:           []OCIHookSpec{{Stage: HookCreateRuntime, Path: "/usr/libexec/micropod/hooks/net-setup"}},
		},
	}

	obs, err := ValidateAndRealizeContract(valid, caps)
	if err != nil {
		t.Fatalf("expected valid contract to succeed, got %v", err)
	}
	if !obs.NoNewPrivileges || !obs.ReachableExternally || len(obs.MaskedPaths) == 0 || len(obs.ReadonlyPaths) == 0 {
		t.Fatalf("unexpected observed guest state: %+v", obs)
	}

	// Negative 1: Unknown mount propagation NEVER silently downgrades.
	badProp := valid
	badProp.Mounts = []RuntimeMountSpec{{Type: "bind", Source: "/workspace/job-a/src", Destination: "/src", Propagation: "bogus"}}
	if _, err := ValidateAndRealizeContract(badProp, caps); !errors.Is(err, ErrUnsupportedRuntimeControl) {
		t.Fatalf("expected ErrUnsupportedRuntimeControl for unknown propagation, got %v", err)
	}

	// Negative 2: rshared refused on shared engine (no silent downgrade to rprivate).
	sharedProp := valid
	sharedProp.Mounts = []RuntimeMountSpec{{Type: "bind", Source: "/workspace/job-a/src", Destination: "/src", Propagation: "rshared"}}
	if _, err := ValidateAndRealizeContract(sharedProp, caps); !errors.Is(err, ErrUnsupportedRuntimeControl) {
		t.Fatalf("expected ErrUnsupportedRuntimeControl for rshared on shared engine, got %v", err)
	}

	// Negative 3: idmapped mount fails closed when kernel lacks support.
	noIDMapCaps := caps
	noIDMapCaps.IDMappedMounts = false
	if _, err := ValidateAndRealizeContract(valid, noIDMapCaps); !errors.Is(err, ErrUnsupportedRuntimeControl) {
		t.Fatalf("expected ErrUnsupportedRuntimeControl when kernel lacks idmapped mounts, got %v", err)
	}

	// Negative 4: AppArmor/SELinux requested when kernel lacks LSM fails closed instead of silently ignoring.
	withAA := valid
	withAA.Security.AppArmorProfile = "docker-default"
	if _, err := ValidateAndRealizeContract(withAA, caps); !errors.Is(err, ErrUnsupportedRuntimeControl) {
		t.Fatalf("expected ErrUnsupportedRuntimeControl for unavailable AppArmor, got %v", err)
	}
	withSE := valid
	withSE.Security.SELinuxLabel = "system_u:system_r:container_t:s0"
	if _, err := ValidateAndRealizeContract(withSE, caps); !errors.Is(err, ErrUnsupportedRuntimeControl) {
		t.Fatalf("expected ErrUnsupportedRuntimeControl for unavailable SELinux, got %v", err)
	}

	// Negative 5: --privileged does NOT imply host device passthrough without explicit AllowHostDevices.
	privSingle := valid
	privSingle.SharedEngine = false
	privSingle.Security.Privileged = true
	privSingle.Security.AllowHostDevices = false
	privSingle.Security.Devices = []string{"/dev/kvm"}
	if _, err := ValidateAndRealizeContract(privSingle, caps); !errors.Is(err, ErrDevicePolicyRefused) {
		t.Fatalf("expected ErrDevicePolicyRefused for host device without AllowHostDevices, got %v", err)
	}

	// Negative 6: Host-wide sysctl refused; untrusted hook outside AllowedHookDirs refused.
	badSysctl := valid
	badSysctl.Security.Sysctls = map[string]string{"vm.overcommit_memory": "1"}
	if _, err := ValidateAndRealizeContract(badSysctl, caps); !errors.Is(err, ErrSysctlPolicyRefused) {
		t.Fatalf("expected ErrSysctlPolicyRefused for host-wide sysctl, got %v", err)
	}
	badHook := valid
	badHook.Security.Hooks = []OCIHookSpec{{Stage: HookPrestart, Path: "/tmp/untrusted-hook.sh"}}
	if _, err := ValidateAndRealizeContract(badHook, caps); !errors.Is(err, ErrHookAuthorityRefused) {
		t.Fatalf("expected ErrHookAuthorityRefused for untrusted hook path, got %v", err)
	}
}

func TestRuntimeContractsNamespaceModesAndCrossJobIsolation(t *testing.T) {
	caps := fullHostCapabilities()

	// Network=none yields loopback-only reachability=false; Network=host explains guest Linux domain meaning.
	noneNet := RuntimeWorkloadContract{
		Owner: "o1", DomainID: "vm-1",
		Namespaces: RuntimeNamespaceConfig{Network: RuntimeNamespaceRef{Mode: NSModeNone}},
	}
	obsNone, err := ValidateAndRealizeContract(noneNet, caps)
	if err != nil || obsNone.ReachableExternally {
		t.Fatalf("expected network=none to be non-reachable externally: obs=%+v err=%v", obsNone, err)
	}

	hostNet := RuntimeWorkloadContract{
		Owner: "o1", DomainID: "vm-1", SharedEngine: false, AllowHostNamespace: true,
		Namespaces: RuntimeNamespaceConfig{Network: RuntimeNamespaceRef{Mode: NSModeHost}},
	}
	obsHost, err := ValidateAndRealizeContract(hostNet, caps)
	if err != nil || obsHost.DomainMeaning == "" {
		t.Fatalf("expected host netns on single-tenant VM to succeed with domain meaning: obs=%+v err=%v", obsHost, err)
	}
	// net.* sysctl refused when sharing host network namespace!
	hostNet.Security.Sysctls = map[string]string{"net.ipv4.ip_forward": "1"}
	if _, err := ValidateAndRealizeContract(hostNet, caps); !errors.Is(err, ErrSysctlPolicyRefused) {
		t.Fatalf("expected ErrSysctlPolicyRefused for net.* under host netns, got %v", err)
	}

	// Cross-owner container:<id> namespace join is refused.
	crossNS := RuntimeWorkloadContract{
		Owner: "o1", DomainID: "vm-1",
		Namespaces: RuntimeNamespaceConfig{
			Network: RuntimeNamespaceRef{Mode: NSModeContainer, TargetContainer: "ctr-b", TargetOwner: "o2", TargetDomainID: "vm-2"},
		},
	}
	if _, err := ValidateAndRealizeContract(crossNS, caps); !errors.Is(err, ErrCrossJobIsolationViolation) {
		t.Fatalf("expected ErrCrossJobIsolationViolation on cross-owner container ns join, got %v", err)
	}

	// Independent VM jobs with disjoint roots/namespaces/devices pass; overlapping writable roots fail!
	jobA := RuntimeWorkloadContract{
		Owner: "owner-a", DomainID: "vm-a",
		Namespaces: DefaultIsolatedNamespaces(),
		Mounts:     []RuntimeMountSpec{{Type: "bind", Source: "/workspace/a", Destination: "/work"}},
	}
	jobB := RuntimeWorkloadContract{
		Owner: "owner-b", DomainID: "vm-b",
		Namespaces: DefaultIsolatedNamespaces(),
		Mounts:     []RuntimeMountSpec{{Type: "bind", Source: "/workspace/b", Destination: "/work"}},
	}
	if err := ValidateCrossJobIsolation(jobA, jobB); err != nil {
		t.Fatalf("disjoint jobs should pass isolation check: %v", err)
	}

	jobBOverlap := jobB
	jobBOverlap.Mounts = []RuntimeMountSpec{{Type: "bind", Source: "/workspace/a/sub", Destination: "/work"}}
	if err := ValidateCrossJobIsolation(jobA, jobBOverlap); !errors.Is(err, ErrCrossJobIsolationViolation) {
		t.Fatalf("expected ErrCrossJobIsolationViolation on overlapping writable host roots, got %v", err)
	}
}

func TestRuntimeContractsRootlessQualificationAndCapabilityMatrix(t *testing.T) {
	caps := fullHostCapabilities()
	ranges, err := ParseSubIDFile("# comment\nmicropod:100000:65536\nother:165536:65536\n")
	if err != nil || len(ranges) != 2 || ranges[0].Start != 100000 || ranges[0].Count != 65536 {
		t.Fatalf("ParseSubIDFile failed: %+v err=%v", ranges, err)
	}

	rootlessJob := RuntimeWorkloadContract{
		Owner: "ci-user", DomainID: "alloc-rootless-1",
		Namespaces: DefaultIsolatedNamespaces(),
		Mounts:     []RuntimeMountSpec{{Type: "bind", Source: "/home/ci/repo", Destination: "/src", Propagation: "rprivate"}},
		Rootless: &RootlessExecutionContext{
			Enabled:             true,
			HostUID:             1001,
			HostGID:             1001,
			SubUID:              ranges[0],
			SubGID:              ranges[0],
			DelegatedCgroupRoot: "/sys/fs/cgroup/user.slice/user-1001.slice",
			DelegatedControl:    []string{"cpu", "memory", "pids"},
			RootlessNetworkMode: "rootlesskit-builtin",
		},
	}
	obs, err := ValidateAndRealizeContract(rootlessJob, caps)
	if err != nil || !obs.RootlessActive || obs.MappedSubUIDCount != 65536 {
		t.Fatalf("expected valid rootless contract, got obs=%+v err=%v", obs, err)
	}

	// Rootless cannot run as host UID 0, cannot lack delegated pids controller, and cannot claim host devices.
	badUID := rootlessJob
	badRL := *rootlessJob.Rootless
	badRL.HostUID = 0
	badUID.Rootless = &badRL
	if _, err := ValidateAndRealizeContract(badUID, caps); !errors.Is(err, ErrRootlessContractViolation) {
		t.Fatalf("expected ErrRootlessContractViolation for host UID 0, got %v", err)
	}

	missingCG := rootlessJob
	missingRL := *rootlessJob.Rootless
	missingRL.DelegatedControl = []string{"cpu", "memory"}
	missingCG.Rootless = &missingRL
	if _, err := ValidateAndRealizeContract(missingCG, caps); !errors.Is(err, ErrRootlessContractViolation) {
		t.Fatalf("expected ErrRootlessContractViolation for missing delegated pids controller, got %v", err)
	}

	// Capability matrix distinguishes required blockers from optional LSM/CRIU extensions & VM checkpoints (#172).
	matrix := BuildRuntimeCapabilityMatrix(caps)
	if len(matrix.ReleaseBlockers) != 0 {
		t.Fatalf("expected zero release blockers with full required caps, got %v", matrix.ReleaseBlockers)
	}
	if matrix.CheckpointMatrix.CRIUProcessCheckpointSupported || matrix.CheckpointMatrix.VMDiskCheckpointOwner != "#172" {
		t.Fatalf("unexpected checkpoint matrix: %+v", matrix.CheckpointMatrix)
	}

	brokenCaps := caps
	brokenCaps.Seccomp = false
	brokenMatrix := BuildRuntimeCapabilityMatrix(brokenCaps)
	if len(brokenMatrix.ReleaseBlockers) != 1 || brokenMatrix.ReleaseBlockers[0] != "seccomp" {
		t.Fatalf("missing required control seccomp must surface as release blocker: %+v", brokenMatrix.ReleaseBlockers)
	}
}
