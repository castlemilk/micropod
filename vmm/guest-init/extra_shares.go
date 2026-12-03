package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	volumePolicyFileName = "volumes-policy.json"
	mountedSharesFile    = "/run/micropod/mounted-shares.json"
)

var extraShareNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// extraShareSpec is one entry of the host-rendered volumes-policy.json shares
// array (matching HVFMachineVolumePolicy.RenderedGuestPolicy.ShareEntry).
type extraShareSpec struct {
	Name          string `json:"name"`
	Tag           string `json:"tag"`
	HostPath      string `json:"hostPath"`
	GuestPath     string `json:"guestPath"`
	ReadOnly      bool   `json:"readOnly"`
	DefaultAccess string `json:"defaultAccess"`
	Required      bool   `json:"required"`
}

type extraSharesFile struct {
	Version int              `json:"version"`
	Shares  []extraShareSpec `json:"shares"`
}

// mountedShareRecord is written by guest init to /run/micropod/mounted-shares.json
// so the engine knows which extra virtio-fs shares mounted at boot.
type mountedShareRecord struct {
	Name      string `json:"name"`
	Tag       string `json:"tag"`
	HostPath  string `json:"hostPath"`
	GuestPath string `json:"guestPath"`
	ReadOnly  bool   `json:"readOnly"`
}

// parseExtraShares decodes and validates the shares array from
// volumes-policy.json. Entries that fail validation are returned alongside an
// error list rather than aborting boot for valid shares.
func parseExtraShares(data []byte, workspace string) ([]extraShareSpec, []error) {
	var f extraSharesFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, []error{fmt.Errorf("decode %s: %w", volumePolicyFileName, err)}
	}
	if f.Version != 0 && f.Version != 1 {
		return nil, []error{fmt.Errorf("unsupported %s version %d", volumePolicyFileName, f.Version)}
	}
	var valid []extraShareSpec
	var errs []error
	seenName := map[string]bool{}
	seenGuest := map[string]bool{}
	for _, sh := range f.Shares {
		if err := validateExtraShare(sh, workspace); err != nil {
			errs = append(errs, fmt.Errorf("share %q: %w", sh.Name, err))
			continue
		}
		if seenName[sh.Name] {
			errs = append(errs, fmt.Errorf("share %q: duplicate share name", sh.Name))
			continue
		}
		if seenGuest[sh.GuestPath] {
			errs = append(errs, fmt.Errorf("share %q: duplicate guestPath %q", sh.Name, sh.GuestPath))
			continue
		}
		seenName[sh.Name] = true
		seenGuest[sh.GuestPath] = true
		valid = append(valid, sh)
	}
	return valid, errs
}

func validateExtraShare(sh extraShareSpec, workspace string) error {
	if !extraShareNameRE.MatchString(sh.Name) {
		return fmt.Errorf("invalid share name %q", sh.Name)
	}
	wantTag := "mp-vol-" + sh.Name
	if sh.Tag != wantTag {
		return fmt.Errorf("tag %q does not match expected %q", sh.Tag, wantTag)
	}
	gp := sh.GuestPath
	if !utf8.ValidString(gp) || !path.IsAbs(gp) || gp == "/" ||
		path.Clean(gp) != gp || strings.ContainsAny(gp, "\x00:") {
		return fmt.Errorf("guestPath %q must be a canonical absolute path", gp)
	}
	if reserved := reservedOverlap(gp); reserved != "" {
		return fmt.Errorf("guestPath %q would collide with guest %s", gp, reserved)
	}
	if workspace != "" && (gp == workspace || within(workspace, gp)) {
		return fmt.Errorf("guestPath %q would hide workspace %q", gp, workspace)
	}
	return nil
}

func loadExtraSharesFromFile(policyPath, workspace string) ([]extraShareSpec, []error) {
	data, err := os.ReadFile(policyPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, []error{fmt.Errorf("read %s: %w", policyPath, err)}
	}
	return parseExtraShares(data, workspace)
}

func writeMountedSharesFile(dst string, mounted []mountedShareRecord) error {
	if mounted == nil {
		mounted = []mountedShareRecord{}
	}
	data, err := json.MarshalIndent(mounted, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}
