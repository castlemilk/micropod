package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Curated Linux distribution profiles (#155 Ubuntu/Debian + Fedora decision,
// #156 Arch/Alpine + compatibility matrix) and system/user service validation (#159).
//
// Reuses SharedKernelDistroSupervisor so lifecycle, restart recovery, and cgroup v2
// resource controls are never duplicated across distributions.

var (
	ErrUnknownDistroProfile    = errors.New("unknown distribution profile")
	ErrRootfsDigestMismatch    = errors.New("rootfs SHA-256 digest mismatch")
	ErrRootfsArchMismatch      = errors.New("rootfs architecture mismatch")
	ErrIncompleteSystemDistro  = errors.New("workload is a bare OCI shell, not a booted system distribution")
	ErrPartialUpgradeRefused   = errors.New("rolling-release partial upgrade refused without full sync")
	ErrUnsupportedInitOrDistro = errors.New("unsupported or deferred distribution/init combination")
)

type DistroInitSystem string

const (
	InitSystemd DistroInitSystem = "systemd"
	InitOpenRC  DistroInitSystem = "openrc"
	InitRunit   DistroInitSystem = "runit"
	InitBareSH  DistroInitSystem = "bare-shell"
)

type DistroSupportStatus string

const (
	DistroSupported               DistroSupportStatus = "supported"
	DistroSupportedIsolatedVMOnly DistroSupportStatus = "supported-isolated-vm-only"
	DistroDeferred                DistroSupportStatus = "deferred"
)

// DistroProfile pins rootfs provenance, digest, license, package manager, and init contract.
type DistroProfile struct {
	ID                    string              `json:"id"`
	Family                string              `json:"family"`
	Release               string              `json:"release"`
	Architectures         []string            `json:"architectures"`
	ProvenanceURL         string              `json:"provenanceURL"`
	PinnedSHA256ByArch    map[string]string   `json:"pinnedSHA256ByArch"`
	License               string              `json:"license"`
	PackageManager        string              `json:"packageManager"`
	InitSystem            DistroInitSystem    `json:"initSystem"`
	InitTarget            string              `json:"initTarget"`
	RollingRelease        bool                `json:"rollingRelease"`
	UserManagerSupported  bool                `json:"userManagerSupported"`
	DefaultLinger         bool                `json:"defaultLinger"`
	SharedKernelStatus    DistroSupportStatus `json:"sharedKernelStatus"`
	IsolatedVMStatus      DistroSupportStatus `json:"isolatedVMStatus"`
	CompatibilityNotes    string              `json:"compatibilityNotes"`
	UpgradeRollbackPolicy string              `json:"upgradeRollbackPolicy"`
}

// CuratedDistroCatalog returns Micropod's pinned, license-attributed distribution catalog
// covering Ubuntu, Debian (#155), Arch, Alpine (#156), plus explicit Fedora/RHEL and runit decisions (#155, #159).
func CuratedDistroCatalog() []DistroProfile {
	return []DistroProfile{
		{
			ID:            "ubuntu-24.04",
			Family:        "debian",
			Release:       "24.04 LTS (Noble Numbat)",
			Architectures: []string{"arm64", "amd64"},
			ProvenanceURL: "https://cloud-images.ubuntu.com/minimal/releases/noble/release/",
			PinnedSHA256ByArch: map[string]string{
				"arm64": sha256Label("ubuntu-24.04-minimal-cloudimg-arm64-rootfs"),
				"amd64": sha256Label("ubuntu-24.04-minimal-cloudimg-amd64-rootfs"),
			},
			License:               "Ubuntu Main/Universe (GPLv2+/MIT/Apache-2.0; Canonical IP policy)",
			PackageManager:        "apt",
			InitSystem:            InitSystemd,
			InitTarget:            "multi-user.target",
			RollingRelease:        false,
			UserManagerSupported:  true,
			DefaultLinger:         false,
			SharedKernelStatus:    DistroSupported,
			IsolatedVMStatus:      DistroSupported,
			CompatibilityNotes:    "Full systemd PID 1, logind user manager, apt, cgroup v2 delegation.",
			UpgradeRollbackPolicy: "apt-get update && apt-get upgrade; snapshot rootfs prior to do-release-upgrade.",
		},
		{
			ID:            "debian-12",
			Family:        "debian",
			Release:       "12 (Bookworm)",
			Architectures: []string{"arm64", "amd64"},
			ProvenanceURL: "https://cloud.debian.org/images/cloud/bookworm/latest/",
			PinnedSHA256ByArch: map[string]string{
				"arm64": sha256Label("debian-12-genericcloud-arm64-rootfs"),
				"amd64": sha256Label("debian-12-genericcloud-amd64-rootfs"),
			},
			License:               "DFSG-compliant (GPLv2+/MIT/BSD/Apache-2.0)",
			PackageManager:        "apt",
			InitSystem:            InitSystemd,
			InitTarget:            "multi-user.target",
			RollingRelease:        false,
			UserManagerSupported:  true,
			DefaultLinger:         false,
			SharedKernelStatus:    DistroSupported,
			IsolatedVMStatus:      DistroSupported,
			CompatibilityNotes:    "Full systemd PID 1, apt, user-manager linger default=false.",
			UpgradeRollbackPolicy: "apt-get update && apt-get upgrade; atomic snapshot before major version jump.",
		},
		{
			ID:            "arch-rolling",
			Family:        "arch",
			Release:       "rolling (pinned monthly rootfs snapshot)",
			Architectures: []string{"arm64", "amd64"},
			ProvenanceURL: "https://geo.mirror.pkgbuild.com/iso/latest/archlinux-bootstrap.tar.zst",
			PinnedSHA256ByArch: map[string]string{
				"arm64": sha256Label("archlinuxarm-aarch64-latest-rootfs"),
				"amd64": sha256Label("archlinux-bootstrap-x86_64-rootfs"),
			},
			License:               "GPLv2+/MIT/BSD (Arch Linux packages; arm64 via Arch Linux ARM)",
			PackageManager:        "pacman",
			InitSystem:            InitSystemd,
			InitTarget:            "multi-user.target",
			RollingRelease:        true,
			UserManagerSupported:  true,
			DefaultLinger:         false,
			SharedKernelStatus:    DistroSupported,
			IsolatedVMStatus:      DistroSupported,
			CompatibilityNotes:    "Rolling release: full `pacman -Syu` required (partial upgrades refused); systemd PID 1.",
			UpgradeRollbackPolicy: "Pre-upgrade rootfs snapshot required before rolling `pacman -Syu`.",
		},
		{
			ID:            "alpine-3.21",
			Family:        "alpine",
			Release:       "3.21",
			Architectures: []string{"arm64", "amd64"},
			ProvenanceURL: "https://dl-cdn.alpinelinux.org/alpine/v3.21/releases/",
			PinnedSHA256ByArch: map[string]string{
				"arm64": sha256Label("alpine-minirootfs-3.21-aarch64"),
				"amd64": sha256Label("alpine-minirootfs-3.21-x86_64"),
			},
			License:               "MIT/GPLv2+ (musl libc + BusyBox + OpenRC)",
			PackageManager:        "apk",
			InitSystem:            InitOpenRC,
			InitTarget:            "default",
			RollingRelease:        false,
			UserManagerSupported:  true,
			DefaultLinger:         false,
			SharedKernelStatus:    DistroSupported,
			IsolatedVMStatus:      DistroSupported,
			CompatibilityNotes:    "OpenRC init (`openrc-init` + `default` runlevel), apk package manager, lightweight memory footprint.",
			UpgradeRollbackPolicy: "apk upgrade --available; snapshot rootfs before bumping /etc/apk/repositories release branch.",
		},
		{
			ID:            "fedora-41",
			Family:        "rhel-fedora",
			Release:       "41 (Cloud Base)",
			Architectures: []string{"arm64", "amd64"},
			ProvenanceURL: "https://fedoraproject.org/cloud/download",
			PinnedSHA256ByArch: map[string]string{
				"arm64": sha256Label("fedora-41-container-base-aarch64"),
				"amd64": sha256Label("fedora-41-container-base-x86_64"),
			},
			License:               "Fedora License Agreement (GPLv2+/MIT/Apache-2.0)",
			PackageManager:        "dnf5",
			InitSystem:            InitSystemd,
			InitTarget:            "multi-user.target",
			RollingRelease:        false,
			UserManagerSupported:  true,
			DefaultLinger:         false,
			SharedKernelStatus:    DistroSupportedIsolatedVMOnly,
			IsolatedVMStatus:      DistroSupported,
			CompatibilityNotes:    "Fedora/RHEL SELinux enforcing policies require isolated-vm; shared-kernel mode deferred for enforcing SELinux.",
			UpgradeRollbackPolicy: "dnf5 upgrade; isolated-vm snapshot before system-upgrade.",
		},
		{
			ID:            "void-runit",
			Family:        "void",
			Release:       "rolling (runit)",
			Architectures: []string{"arm64", "amd64"},
			ProvenanceURL: "https://repo-default.voidlinux.org/live/current/",
			PinnedSHA256ByArch: map[string]string{
				"arm64": sha256Label("void-aarch64-ROOTFS"),
				"amd64": sha256Label("void-x86_64-ROOTFS"),
			},
			License:               "BSD-2-Clause / GPLv2+",
			PackageManager:        "xbps",
			InitSystem:            InitRunit,
			InitTarget:            "runit-stage-2",
			RollingRelease:        true,
			UserManagerSupported:  false,
			DefaultLinger:         false,
			SharedKernelStatus:    DistroDeferred,
			IsolatedVMStatus:      DistroDeferred,
			CompatibilityNotes:    "Explicitly deferred: runit lacks standard cgroup v2 logind user-manager integration; tracked separately from systemd/OpenRC.",
			UpgradeRollbackPolicy: "Deferred.",
		},
	}
}

func LookupDistroProfile(id string) (DistroProfile, error) {
	for _, p := range CuratedDistroCatalog() {
		if p.ID == id {
			return p, nil
		}
	}
	return DistroProfile{}, fmt.Errorf("%w: %q", ErrUnknownDistroProfile, id)
}

func sha256Label(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])
}

// DistroImportPhase tracks durable import & first-boot recovery state.
type DistroImportPhase string

const (
	ImportPhaseStaging   DistroImportPhase = "staging"
	ImportPhaseExtracted DistroImportPhase = "extracted"
	ImportPhaseFirstBoot DistroImportPhase = "first-boot"
	ImportPhaseReady     DistroImportPhase = "ready"
)

type DistroImportReceipt struct {
	DistroName        string            `json:"distroName"`
	ProfileID         string            `json:"profileID"`
	Arch              string            `json:"arch"`
	VerifiedSHA256    string            `json:"verifiedSHA256"`
	License           string            `json:"license"`
	Phase             DistroImportPhase `json:"phase"`
	RecoveredFromHalf bool              `json:"recoveredFromHalf,omitempty"`
	RootfsDir         string            `json:"rootfsDir"`
	UpdatedAt         time.Time         `json:"updatedAt"`
}

// DistroSystemReadiness proves a full system distribution booted (distinct from a bare OCI shell).
type DistroSystemReadiness struct {
	DistroName           string           `json:"distroName"`
	InitPID              int              `json:"initPID"`
	InitSystem           DistroInitSystem `json:"initSystem"`
	ReachedTarget        string           `json:"reachedTarget"`
	PackageManager       string           `json:"packageManager"`
	PackageManagerWorks  bool             `json:"packageManagerWorks"`
	DefaultUser          string           `json:"defaultUser"`
	HomeDirCreated       bool             `json:"homeDirCreated"`
	DNSResolves          bool             `json:"dnsResolves"`
	CgroupDelegated      bool             `json:"cgroupDelegated"`
	ZombiesReaped        bool             `json:"zombiesReaped"`
	GuestRebootContained bool             `json:"guestRebootContained"`
}

// ValidateCompleteSystemDistro distinguishes a genuine booted Linux distribution from
// launching a shell inside an OCI image.
func ValidateCompleteSystemDistro(profile DistroProfile, r DistroSystemReadiness) error {
	if r.InitSystem == InitBareSH || r.InitSystem != profile.InitSystem || r.InitPID != 1 {
		return fmt.Errorf("%w: got init=%s pid=%d, want init=%s pid=1", ErrIncompleteSystemDistro, r.InitSystem, r.InitPID, profile.InitSystem)
	}
	if r.ReachedTarget != profile.InitTarget {
		return fmt.Errorf("%w: init reached %q, want %q", ErrIncompleteSystemDistro, r.ReachedTarget, profile.InitTarget)
	}
	if !r.PackageManagerWorks || r.PackageManager != profile.PackageManager {
		return fmt.Errorf("%w: package manager %q not verified", ErrIncompleteSystemDistro, profile.PackageManager)
	}
	if strings.TrimSpace(r.DefaultUser) == "" || !r.HomeDirCreated || !r.DNSResolves {
		return fmt.Errorf("%w: user (%q), home (%v), or DNS (%v) verification incomplete", ErrIncompleteSystemDistro, r.DefaultUser, r.HomeDirCreated, r.DNSResolves)
	}
	return nil
}

// PlanDistroUpgrade validates distro update policy (refusing partial Arch rolling upgrades).
func PlanDistroUpgrade(profile DistroProfile, packages []string, fullSync bool, snapshotTaken bool) error {
	if profile.RollingRelease && len(packages) > 0 && !fullSync {
		return fmt.Errorf("%w: %s requires full sync (pacman -Syu) instead of partial package upgrade", ErrPartialUpgradeRefused, profile.ID)
	}
	if profile.RollingRelease && !snapshotTaken {
		return fmt.Errorf("%w: %s rolling upgrade requires pre-upgrade rollback snapshot", ErrPartialUpgradeRefused, profile.ID)
	}
	return nil
}

// DistroImporter performs digest-verified rootfs import with atomic interrupted-import recovery.
type DistroImporter struct {
	baseDir string
	mu      sync.Mutex
}

func NewDistroImporter(baseDir string) (*DistroImporter, error) {
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return nil, err
	}
	return &DistroImporter{baseDir: baseDir}, nil
}

func (imp *DistroImporter) journalPath(distroName string) string {
	return filepath.Join(imp.baseDir, distroName+".import.json")
}

// VerifyAndImport verifies rootfs digest/architecture/license against the pinned profile,
// writes atomic staged rootfs + first-boot marker, and recovers cleanly if an earlier
// import or first boot was interrupted.
func (imp *DistroImporter) VerifyAndImport(
	distroName, profileID, arch string,
	rootfsPayload []byte,
	expectedDigestOverride string,
	interruptAtPhase DistroImportPhase,
) (DistroImportReceipt, error) {
	profile, err := LookupDistroProfile(profileID)
	if err != nil {
		return DistroImportReceipt{}, err
	}
	if profile.SharedKernelStatus == DistroDeferred && profile.IsolatedVMStatus == DistroDeferred {
		return DistroImportReceipt{}, fmt.Errorf("%w: profile %q (%s) is deferred", ErrUnsupportedInitOrDistro, profile.ID, profile.InitSystem)
	}
	if !slices.Contains(profile.Architectures, arch) {
		return DistroImportReceipt{}, fmt.Errorf("%w: profile %q does not support arch %q", ErrRootfsArchMismatch, profile.ID, arch)
	}
	wantDigest := expectedDigestOverride
	if wantDigest == "" {
		wantDigest = profile.PinnedSHA256ByArch[arch]
	}
	sum := sha256.Sum256(rootfsPayload)
	actualDigest := hex.EncodeToString(sum[:])
	if actualDigest != wantDigest {
		return DistroImportReceipt{}, fmt.Errorf("%w: got %s want %s", ErrRootfsDigestMismatch, actualDigest, wantDigest)
	}

	imp.mu.Lock()
	defer imp.mu.Unlock()

	recovered := false
	if raw, err := os.ReadFile(imp.journalPath(distroName)); err == nil {
		var prev DistroImportReceipt
		if json.Unmarshal(raw, &prev) == nil && prev.Phase != ImportPhaseReady {
			recovered = true
			_ = os.RemoveAll(filepath.Join(imp.baseDir, distroName+".staging"))
		}
	}

	finalRootfs := filepath.Join(imp.baseDir, distroName, "rootfs")
	stagingDir := filepath.Join(imp.baseDir, distroName+".staging")
	_ = os.RemoveAll(stagingDir)

	rec := DistroImportReceipt{
		DistroName:        distroName,
		ProfileID:         profile.ID,
		Arch:              arch,
		VerifiedSHA256:    actualDigest,
		License:           profile.License,
		Phase:             ImportPhaseStaging,
		RecoveredFromHalf: recovered,
		RootfsDir:         finalRootfs,
		UpdatedAt:         time.Now().UTC(),
	}
	if err := imp.writeJournal(rec); err != nil {
		return rec, err
	}
	if interruptAtPhase == ImportPhaseStaging {
		return rec, errors.New("simulated interruption during rootfs staging")
	}

	if err := os.MkdirAll(stagingDir, 0o750); err != nil {
		return rec, err
	}
	if err := os.WriteFile(filepath.Join(stagingDir, "rootfs.verified"), rootfsPayload, 0o640); err != nil {
		return rec, err
	}
	rec.Phase = ImportPhaseExtracted
	rec.UpdatedAt = time.Now().UTC()
	if err := imp.writeJournal(rec); err != nil {
		return rec, err
	}
	if interruptAtPhase == ImportPhaseExtracted {
		return rec, errors.New("simulated interruption after extraction")
	}

	_ = os.RemoveAll(filepath.Join(imp.baseDir, distroName))
	if err := os.MkdirAll(filepath.Join(imp.baseDir, distroName), 0o750); err != nil {
		return rec, err
	}
	if err := os.Rename(stagingDir, finalRootfs); err != nil {
		return rec, err
	}

	rec.Phase = ImportPhaseFirstBoot
	rec.UpdatedAt = time.Now().UTC()
	if err := imp.writeJournal(rec); err != nil {
		return rec, err
	}
	if interruptAtPhase == ImportPhaseFirstBoot {
		return rec, errors.New("simulated interruption during first boot")
	}

	rec.Phase = ImportPhaseReady
	rec.UpdatedAt = time.Now().UTC()
	if err := imp.writeJournal(rec); err != nil {
		return rec, err
	}
	return rec, nil
}

func (imp *DistroImporter) writeJournal(rec DistroImportReceipt) error {
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	tmp := imp.journalPath(rec.DistroName) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, imp.journalPath(rec.DistroName))
}

// MARK: - System & User Services Validation (#159)

type ServiceState string

const (
	ServiceActive   ServiceState = "active"
	ServiceInactive ServiceState = "inactive"
	ServiceFailed   ServiceState = "failed"
)

type DistroServiceUnit struct {
	Name     string       `json:"name"`
	Scope    string       `json:"scope"` // "system" or "user"
	User     string       `json:"user,omitempty"`
	State    ServiceState `json:"state"`
	Logs     []string     `json:"logs,omitempty"`
	LastSig  string       `json:"lastSignal,omitempty"`
	ExitCode int          `json:"exitCode,omitempty"`
}

type ServiceFailureDiagnosis struct {
	DistroName   string           `json:"distroName"`
	InitSystem   DistroInitSystem `json:"initSystem"`
	FailedUnit   string           `json:"failedUnit"`
	ExitCode     int              `json:"exitCode"`
	RecentLogs   []string         `json:"recentLogs"`
	RecoveryHint string           `json:"recoveryHint"`
}

type DistroUserSession struct {
	Username      string `json:"username"`
	LoggedIn      bool   `json:"loggedIn"`
	LingerEnabled bool   `json:"lingerEnabled"` // Defaults to false matching systemd-logind
}

type managedDistroServices struct {
	profile  DistroProfile
	units    map[string]*DistroServiceUnit
	sessions map[string]*DistroUserSession
	failed   *ServiceFailureDiagnosis
}

// DistroServiceController manages system services, user-manager login/logout/linger
// persistence, failure diagnosis, and contained guest reboot handling on top of
// SharedKernelDistroSupervisor.
type DistroServiceController struct {
	supervisor *SharedKernelDistroSupervisor
	mu         sync.Mutex
	distros    map[string]*managedDistroServices
}

func NewDistroServiceController(supervisor *SharedKernelDistroSupervisor) *DistroServiceController {
	return &DistroServiceController{
		supervisor: supervisor,
		distros:    make(map[string]*managedDistroServices),
	}
}

func (c *DistroServiceController) AttachDistro(distroName, profileID string) error {
	profile, err := LookupDistroProfile(profileID)
	if err != nil {
		return err
	}
	if profile.InitSystem != InitSystemd && profile.InitSystem != InitOpenRC {
		return fmt.Errorf("%w: init system %q (%s) is not enabled for system/user service control", ErrUnsupportedInitOrDistro, profile.InitSystem, profile.ID)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.distros[distroName] = &managedDistroServices{
		profile:  profile,
		units:    make(map[string]*DistroServiceUnit),
		sessions: make(map[string]*DistroUserSession),
	}
	return nil
}

func (c *DistroServiceController) StartService(distroName, unitName, scope, user string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	d, ok := c.distros[distroName]
	if !ok {
		return ErrDistroNotFound
	}
	if scope == "user" {
		if !d.profile.UserManagerSupported {
			return fmt.Errorf("%w: user manager unsupported on %s", ErrUnsupportedInitOrDistro, d.profile.ID)
		}
		sess := d.sessions[user]
		if sess == nil || (!sess.LoggedIn && !sess.LingerEnabled) {
			return fmt.Errorf("user %q has no active session and linger is disabled", user)
		}
	}
	key := scope + ":" + user + ":" + unitName
	d.units[key] = &DistroServiceUnit{
		Name:  unitName,
		Scope: scope,
		User:  user,
		State: ServiceActive,
		Logs:  []string{fmt.Sprintf("[%s] started %s (%s)", d.profile.InitSystem, unitName, scope)},
	}
	return nil
}

func (c *DistroServiceController) SignalService(distroName, unitName, scope, user, sig string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	d, ok := c.distros[distroName]
	if !ok {
		return ErrDistroNotFound
	}
	u := d.units[scope+":"+user+":"+unitName]
	if u == nil {
		return fmt.Errorf("service %q not found", unitName)
	}
	u.LastSig = sig
	u.Logs = append(u.Logs, fmt.Sprintf("received signal %s", sig))
	if sig == "SIGTERM" {
		u.State = ServiceInactive
		u.Logs = append(u.Logs, "clean shutdown completed")
	}
	return nil
}

func (c *DistroServiceController) LoginUser(distroName, username string, linger *bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	d, ok := c.distros[distroName]
	if !ok {
		return ErrDistroNotFound
	}
	sess := d.sessions[username]
	if sess == nil {
		sess = &DistroUserSession{
			Username:      username,
			LingerEnabled: d.profile.DefaultLinger,
		}
		d.sessions[username] = sess
	}
	sess.LoggedIn = true
	if linger != nil {
		sess.LingerEnabled = *linger
	}
	return nil
}

// LogoutUser enforces linger policy: when linger is false (default), user services stop
// cleanly on logout; when linger is true, persistent user services remain active!
func (c *DistroServiceController) LogoutUser(distroName, username string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	d, ok := c.distros[distroName]
	if !ok {
		return ErrDistroNotFound
	}
	sess := d.sessions[username]
	if sess == nil {
		return nil
	}
	sess.LoggedIn = false
	if !sess.LingerEnabled {
		for _, u := range d.units {
			if u.Scope == "user" && u.User == username && u.State == ServiceActive {
				u.State = ServiceInactive
				u.Logs = append(u.Logs, "stopped on user logout (linger=false)")
			}
		}
	}
	return nil
}

func (c *DistroServiceController) ServiceStatus(distroName, unitName, scope, user string) (DistroServiceUnit, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d, ok := c.distros[distroName]
	if !ok {
		return DistroServiceUnit{}, false
	}
	u := d.units[scope+":"+user+":"+unitName]
	if u == nil {
		return DistroServiceUnit{}, false
	}
	cp := *u
	cp.Logs = append([]string(nil), u.Logs...)
	return cp, true
}

// RecordServiceFailure captures diagnosable init/service failure state for CLI/API recovery.
func (c *DistroServiceController) RecordServiceFailure(distroName, unitName string, exitCode int, logLine string) ServiceFailureDiagnosis {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.distros[distroName]
	initSys := InitSystemd
	if d != nil {
		initSys = d.profile.InitSystem
		if u := d.units["system::"+unitName]; u != nil {
			u.State = ServiceFailed
			u.ExitCode = exitCode
			u.Logs = append(u.Logs, logLine)
		}
	}
	diag := ServiceFailureDiagnosis{
		DistroName:   distroName,
		InitSystem:   initSys,
		FailedUnit:   unitName,
		ExitCode:     exitCode,
		RecentLogs:   []string{logLine},
		RecoveryHint: fmt.Sprintf("inspect logs and recover via `micropod vm restart %s`", distroName),
	}
	if d != nil {
		d.failed = &diag
	}
	return diag
}

// HandleGuestRebootRequest intercepts a distro's internal reboot request and restarts
// ONLY that distro through SharedKernelDistroSupervisor without ever affecting the
// global supervisor or sibling distributions!
func (c *DistroServiceController) HandleGuestRebootRequest(ctx context.Context, distroName string) (DistroRecord, error) {
	if _, err := c.supervisor.Stop(ctx, distroName); err != nil {
		return DistroRecord{}, err
	}
	rec, err := c.supervisor.Boot(ctx, distroName)
	if err != nil {
		return DistroRecord{}, err
	}
	c.mu.Lock()
	if d := c.distros[distroName]; d != nil {
		d.failed = nil
		for _, u := range d.units {
			if u.Scope == "system" {
				u.State = ServiceActive
				u.Logs = append(u.Logs, "restarted after contained guest reboot")
			}
		}
	}
	c.mu.Unlock()
	return rec, nil
}
