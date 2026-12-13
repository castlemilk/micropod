package main

import (
	"context"
	"errors"
	"testing"
)

func TestCuratedDistroProfilesProvenanceInterruptedImportAndSystemReadiness(t *testing.T) {
	catalog := CuratedDistroCatalog()
	if len(catalog) < 6 {
		t.Fatalf("expected Ubuntu, Debian, Arch, Alpine, Fedora, and runit catalog entries, got %d", len(catalog))
	}

	// Verify Fedora/RHEL and runit compatibility outcomes are explicitly recorded.
	fedora, err := LookupDistroProfile("fedora-41")
	if err != nil || fedora.SharedKernelStatus != DistroSupportedIsolatedVMOnly || fedora.IsolatedVMStatus != DistroSupported {
		t.Fatalf("unexpected Fedora/RHEL profile outcome: %+v err=%v", fedora, err)
	}
	voidRunit, err := LookupDistroProfile("void-runit")
	if err != nil || voidRunit.InitSystem != InitRunit || voidRunit.SharedKernelStatus != DistroDeferred {
		t.Fatalf("unexpected runit compatibility outcome: %+v err=%v", voidRunit, err)
	}

	imp, err := NewDistroImporter(t.TempDir())
	if err != nil {
		t.Fatalf("NewDistroImporter: %v", err)
	}

	// 1. Wrong digest and unsupported arch fail before import.
	ubuntuPayload := []byte("ubuntu-24.04-minimal-cloudimg-arm64-rootfs")
	if _, err := imp.VerifyAndImport("ub1", "ubuntu-24.04", "arm64", []byte("tampered"), "", ""); !errors.Is(err, ErrRootfsDigestMismatch) {
		t.Fatalf("expected ErrRootfsDigestMismatch, got %v", err)
	}
	if _, err := imp.VerifyAndImport("ub1", "ubuntu-24.04", "riscv64", ubuntuPayload, "", ""); !errors.Is(err, ErrRootfsArchMismatch) {
		t.Fatalf("expected ErrRootfsArchMismatch, got %v", err)
	}

	// 2. Interrupted import / first-boot recovers cleanly on retry for Ubuntu, Debian, Arch, and Alpine!
	for _, tc := range []struct {
		name    string
		profile string
		seed    string
		initSys DistroInitSystem
		target  string
		pkgMgr  string
	}{
		{"ub", "ubuntu-24.04", "ubuntu-24.04-minimal-cloudimg-arm64-rootfs", InitSystemd, "multi-user.target", "apt"},
		{"deb", "debian-12", "debian-12-genericcloud-arm64-rootfs", InitSystemd, "multi-user.target", "apt"},
		{"arch", "arch-rolling", "archlinuxarm-aarch64-latest-rootfs", InitSystemd, "multi-user.target", "pacman"},
		{"alp", "alpine-3.21", "alpine-minirootfs-3.21-aarch64", InitOpenRC, "default", "apk"},
	} {
		// Simulate crash during first-boot phase.
		if _, err := imp.VerifyAndImport(tc.name, tc.profile, "arm64", []byte(tc.seed), "", ImportPhaseFirstBoot); err == nil {
			t.Fatalf("%s: expected simulated first-boot interruption", tc.name)
		}
		// Retry recovers cleanly and marks RecoveredFromHalf=true.
		rec, err := imp.VerifyAndImport(tc.name, tc.profile, "arm64", []byte(tc.seed), "", "")
		if err != nil || rec.Phase != ImportPhaseReady || !rec.RecoveredFromHalf || rec.License == "" {
			t.Fatalf("%s: expected clean recovery to Ready: rec=%+v err=%v", tc.name, rec, err)
		}

		prof, _ := LookupDistroProfile(tc.profile)
		// Bare OCI shell fails complete system distro validation!
		bareShell := DistroSystemReadiness{
			DistroName: tc.name, InitPID: 1, InitSystem: InitBareSH, ReachedTarget: "",
			PackageManager: tc.pkgMgr, PackageManagerWorks: true, DefaultUser: "root", HomeDirCreated: true, DNSResolves: true,
		}
		if err := ValidateCompleteSystemDistro(prof, bareShell); !errors.Is(err, ErrIncompleteSystemDistro) {
			t.Fatalf("%s: bare OCI shell must fail ValidateCompleteSystemDistro, got %v", tc.name, err)
		}

		// Booted system distro with init target, pkg manager, user/home, and DNS passes!
		fullBoot := DistroSystemReadiness{
			DistroName: tc.name, InitPID: 1, InitSystem: tc.initSys, ReachedTarget: tc.target,
			PackageManager: tc.pkgMgr, PackageManagerWorks: true, DefaultUser: "dev",
			HomeDirCreated: true, DNSResolves: true, CgroupDelegated: true, ZombiesReaped: true, GuestRebootContained: true,
		}
		if err := ValidateCompleteSystemDistro(prof, fullBoot); err != nil {
			t.Fatalf("%s: full system distro readiness failed: %v", tc.name, err)
		}
	}

	// 3. Arch rolling-release contract refuses partial upgrades and requires pre-upgrade snapshot.
	archProf, _ := LookupDistroProfile("arch-rolling")
	if err := PlanDistroUpgrade(archProf, []string{"openssl"}, false, true); !errors.Is(err, ErrPartialUpgradeRefused) {
		t.Fatalf("expected partial Arch upgrade refused, got %v", err)
	}
	if err := PlanDistroUpgrade(archProf, []string{"openssl"}, true, false); !errors.Is(err, ErrPartialUpgradeRefused) {
		t.Fatalf("expected Arch upgrade without rollback snapshot refused, got %v", err)
	}
	if err := PlanDistroUpgrade(archProf, nil, true, true); err != nil {
		t.Fatalf("expected full Arch sync with snapshot to succeed, got %v", err)
	}
}

func TestDistroSystemAndUserServicesLingerFailureDiagnosisAndContainedReboot(t *testing.T) {
	backend := newFakeDistroBackend()
	sup, err := NewSharedKernelDistroSupervisor(t.TempDir(), SharedKernelCapabilities(false), backend)
	if err != nil {
		t.Fatalf("NewSharedKernelDistroSupervisor: %v", err)
	}
	ctx := context.Background()

	// Create and boot Ubuntu (systemd) and Alpine (OpenRC) via the shared supervisor.
	_, _ = sup.Create("ub-svc", "ubuntu-24.04", DistroResourceLimits{CPUMillicores: 1000, MemoryMaxBytes: 512 << 20, PIDsMax: 128})
	_, _ = sup.Create("alp-svc", "alpine-3.21", DistroResourceLimits{CPUMillicores: 500, MemoryMaxBytes: 128 << 20, PIDsMax: 64})
	ubBoot, _ := sup.Boot(ctx, "ub-svc")
	alpBoot, _ := sup.Boot(ctx, "alp-svc")

	ctrl := NewDistroServiceController(sup)
	if err := ctrl.AttachDistro("ub-svc", "ubuntu-24.04"); err != nil {
		t.Fatalf("AttachDistro ubuntu: %v", err)
	}
	if err := ctrl.AttachDistro("alp-svc", "alpine-3.21"); err != nil {
		t.Fatalf("AttachDistro alpine: %v", err)
	}
	if err := ctrl.AttachDistro("void-test", "void-runit"); !errors.Is(err, ErrUnsupportedInitOrDistro) {
		t.Fatalf("expected deferred runit refusal, got %v", err)
	}

	// System service start, signal, logs, and clean shutdown on both systemd and OpenRC.
	for _, distro := range []string{"ub-svc", "alp-svc"} {
		if err := ctrl.StartService(distro, "sshd", "system", ""); err != nil {
			t.Fatalf("%s start sshd: %v", distro, err)
		}
		if err := ctrl.SignalService(distro, "sshd", "system", "", "SIGHUP"); err != nil {
			t.Fatalf("%s SIGHUP sshd: %v", distro, err)
		}
		if err := ctrl.SignalService(distro, "sshd", "system", "", "SIGTERM"); err != nil {
			t.Fatalf("%s SIGTERM sshd: %v", distro, err)
		}
		st, ok := ctrl.ServiceStatus(distro, "sshd", "system", "")
		if !ok || st.State != ServiceInactive || st.LastSig != "SIGTERM" || len(st.Logs) < 3 {
			t.Fatalf("%s unexpected service state after shutdown: %+v", distro, st)
		}
	}

	// User-manager login/logout and linger policy:
	// User alice uses default linger=false -> user service stops on logout.
	_ = ctrl.LoginUser("ub-svc", "alice", nil)
	if err := ctrl.StartService("ub-svc", "agent-daemon", "user", "alice"); err != nil {
		t.Fatalf("start alice user service: %v", err)
	}
	_ = ctrl.LogoutUser("ub-svc", "alice")
	if st, _ := ctrl.ServiceStatus("ub-svc", "agent-daemon", "user", "alice"); st.State != ServiceInactive {
		t.Fatalf("expected alice user service stopped on logout (linger=false), got %+v", st)
	}

	// User bob opts into linger=true -> persistent user service survives logout!
	lingerTrue := true
	_ = ctrl.LoginUser("ub-svc", "bob", &lingerTrue)
	if err := ctrl.StartService("ub-svc", "bg-worker", "user", "bob"); err != nil {
		t.Fatalf("start bob persistent user service: %v", err)
	}
	_ = ctrl.LogoutUser("ub-svc", "bob")
	if st, _ := ctrl.ServiceStatus("ub-svc", "bg-worker", "user", "bob"); st.State != ServiceActive {
		t.Fatalf("expected bob persistent user service active after logout (linger=true), got %+v", st)
	}

	// Failure diagnosis & contained guest reboot: rebooting ub-svc recovers its failed unit
	// while leaving sibling alp-svc untouched at its exact original InitPID and BootCount!
	_ = ctrl.StartService("ub-svc", "api.service", "system", "")
	diag := ctrl.RecordServiceFailure("ub-svc", "api.service", 1, "bind failed: address already in use")
	if diag.FailedUnit != "api.service" || diag.RecoveryHint == "" {
		t.Fatalf("expected actionable service failure diagnosis, got %+v", diag)
	}

	rebootedUB, err := ctrl.HandleGuestRebootRequest(ctx, "ub-svc")
	if err != nil {
		t.Fatalf("HandleGuestRebootRequest: %v", err)
	}
	if rebootedUB.BootCount != ubBoot.BootCount+1 || rebootedUB.InitPID == ubBoot.InitPID {
		t.Fatalf("expected ub-svc rebooted with incremented BootCount, got %+v", rebootedUB)
	}
	if apiSt, _ := ctrl.ServiceStatus("ub-svc", "api.service", "system", ""); apiSt.State != ServiceActive {
		t.Fatalf("expected api.service recovered active after distro reboot, got %+v", apiSt)
	}

	// Sibling alp-svc and global supervisor were NOT rebooted!
	alpAfter, _ := sup.Get("alp-svc")
	if alpAfter.InitPID != alpBoot.InitPID || alpAfter.BootCount != alpBoot.BootCount {
		t.Fatalf("guest reboot escaped into sibling distro: before=%+v after=%+v", alpBoot, alpAfter)
	}
}
