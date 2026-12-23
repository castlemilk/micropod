package main

import (
	"errors"
	"syscall"
)

// ext4MountOptions are tried in order when mounting ext4 volumes.
// Journaled HVF machine disks (disk.ext4, caches.ext4) accept
// "max_batch_time=0,commit=30", which eliminates jbd2 commit batch stalls
// while reducing periodic host flush cadence. Unjournaled ext4 images (such as
// sandbox root disks unpacked without has_journal) reject "commit=30" with
// EINVAL, so we fall back to "max_batch_time=0" and finally default options.
var ext4MountOptions = []string{
	"max_batch_time=0,commit=30",
	"max_batch_time=0",
	"",
}

type mountFunc func(source, target, fstype string, flags uintptr, data string) error

func mountExt4With(dev, target string, flags uintptr, mountFn mountFunc) error {
	var err error
	for _, opts := range ext4MountOptions {
		err = mountFn(dev, target, "ext4", flags, opts)
		if err == nil || !errors.Is(err, syscall.EINVAL) {
			return err
		}
	}
	return err
}
