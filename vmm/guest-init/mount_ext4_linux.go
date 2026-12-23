//go:build linux

package main

import "syscall"

func mountExt4(dev, target string, flags uintptr) error {
	return mountExt4With(dev, target, flags, syscall.Mount)
}
