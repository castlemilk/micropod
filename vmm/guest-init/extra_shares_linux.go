//go:build linux

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

var mountedExtraSharePaths []string

// mountExtraShares reads volumes-policy.json from the mounted host config share
// and mounts each declared Virtio-FS share (mp-vol-<name>) at its guestPath
// with nosuid,nodev (and MS_RDONLY when readOnly is set). Missing optional
// devices (ENODEV, e.g. an unplugged external volume) are skipped cleanly.
func mountExtraShares(hostConfig, workspace string) {
	if hostConfig != "mounted" {
		return
	}
	policyPath := filepath.Join(hostConfigMount, volumePolicyFileName)
	shares, errs := loadExtraSharesFromFile(policyPath, workspace)
	for _, err := range errs {
		fmt.Fprintf(os.Stderr, "[mp-hvf-init] extra share config: %v\n", err)
	}
	var mounted []mountedShareRecord
	for _, sh := range shares {
		if err := prepareWorkspaceMount(sh.GuestPath); err != nil {
			fmt.Fprintf(os.Stderr, "[mp-hvf-init] prepare extra share %s (%s): %v\n", sh.Name, sh.GuestPath, err)
			if sh.Required {
				reportGuestFailure("extra-share", fmt.Sprintf("prepare %s at %s: %v", sh.Name, sh.GuestPath, err))
			}
			continue
		}
		flags := uintptr(syscall.MS_NOSUID | syscall.MS_NODEV)
		if sh.ReadOnly {
			flags |= syscall.MS_RDONLY
		}
		if err := syscall.Mount(sh.Tag, sh.GuestPath, "virtiofs", flags, ""); err != nil {
			if err == syscall.ENODEV && !sh.Required {
				fmt.Fprintf(os.Stderr, "[mp-hvf-init] extra share %s (%s) not attached by VMM; skipping\n", sh.Name, sh.Tag)
				continue
			}
			fmt.Fprintf(os.Stderr, "[mp-hvf-init] mount extra share %s (%s -> %s): %v\n", sh.Name, sh.Tag, sh.GuestPath, err)
			if sh.Required {
				reportGuestFailure("extra-share", fmt.Sprintf("mount %s (%s -> %s): %v", sh.Name, sh.Tag, sh.GuestPath, err))
			}
			continue
		}
		var st syscall.Statfs_t
		if err := syscall.Statfs(sh.GuestPath, &st); err == nil {
			fmt.Printf("[mp-hvf-init] extra share %s: %s ro=%t nosuid=%t nodev=%t\n",
				sh.Name, sh.GuestPath, st.Flags&stRdonly != 0, st.Flags&stNosuid != 0, st.Flags&stNodev != 0)
		}
		mountedExtraSharePaths = append(mountedExtraSharePaths, sh.GuestPath)
		mounted = append(mounted, mountedShareRecord{
			Name:      sh.Name,
			Tag:       sh.Tag,
			HostPath:  sh.HostPath,
			GuestPath: sh.GuestPath,
			ReadOnly:  sh.ReadOnly,
		})
	}
	if err := writeMountedSharesFile(mountedSharesFile, mounted); err != nil {
		fmt.Fprintf(os.Stderr, "[mp-hvf-init] write %s: %v\n", mountedSharesFile, err)
	}
}

func unmountExtraShares() {
	for i := len(mountedExtraSharePaths) - 1; i >= 0; i-- {
		_ = syscall.Unmount(mountedExtraSharePaths[i], syscall.MNT_DETACH)
	}
}
