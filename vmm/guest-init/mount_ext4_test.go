package main

import (
	"errors"
	"reflect"
	"syscall"
	"testing"
)

func TestMountExt4WithUsesJournaledOptionsFirst(t *testing.T) {
	var tried []string
	err := mountExt4With("/dev/vda", "/newroot", 0x400, func(source, target, fstype string, flags uintptr, data string) error {
		if source != "/dev/vda" || target != "/newroot" || fstype != "ext4" || flags != 0x400 {
			t.Fatalf("unexpected mount args: source=%q target=%q fstype=%q flags=%#x", source, target, fstype, flags)
		}
		tried = append(tried, data)
		return nil
	})
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	want := []string{"max_batch_time=0,commit=30"}
	if !reflect.DeepEqual(tried, want) {
		t.Fatalf("tried=%v, want %v", tried, want)
	}
}

func TestMountExt4WithFallsBackForUnjournaledSandboxExt4(t *testing.T) {
	var tried []string
	err := mountExt4With("/dev/vda", "/newroot", 0, func(source, target, fstype string, flags uintptr, data string) error {
		tried = append(tried, data)
		if data == "max_batch_time=0,commit=30" {
			return syscall.EINVAL
		}
		return nil
	})
	if err != nil {
		t.Fatalf("expected fallback mount to succeed, got %v", err)
	}
	want := []string{"max_batch_time=0,commit=30", "max_batch_time=0"}
	if !reflect.DeepEqual(tried, want) {
		t.Fatalf("tried=%v, want %v", tried, want)
	}
}

func TestMountExt4WithFallsBackToDefaultOptions(t *testing.T) {
	var tried []string
	err := mountExt4With("/dev/vda", "/newroot", 0, func(source, target, fstype string, flags uintptr, data string) error {
		tried = append(tried, data)
		if data != "" {
			return syscall.EINVAL
		}
		return nil
	})
	if err != nil {
		t.Fatalf("expected default-options fallback mount to succeed, got %v", err)
	}
	want := []string{"max_batch_time=0,commit=30", "max_batch_time=0", ""}
	if !reflect.DeepEqual(tried, want) {
		t.Fatalf("tried=%v, want %v", tried, want)
	}
}

func TestMountExt4WithStopsImmediatelyOnNonEINVAL(t *testing.T) {
	var tried []string
	err := mountExt4With("/dev/vda", "/newroot", 0, func(source, target, fstype string, flags uintptr, data string) error {
		tried = append(tried, data)
		return syscall.ENOENT
	})
	if !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("expected ENOENT, got %v", err)
	}
	want := []string{"max_batch_time=0,commit=30"}
	if !reflect.DeepEqual(tried, want) {
		t.Fatalf("tried=%v, want %v", tried, want)
	}
}

func TestMountExt4WithReturnsEINVALWhenAllOptionsFail(t *testing.T) {
	var tried []string
	err := mountExt4With("/dev/vda", "/newroot", 0, func(source, target, fstype string, flags uintptr, data string) error {
		tried = append(tried, data)
		return syscall.EINVAL
	})
	if !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("expected EINVAL, got %v", err)
	}
	want := []string{"max_batch_time=0,commit=30", "max_batch_time=0", ""}
	if !reflect.DeepEqual(tried, want) {
		t.Fatalf("tried=%v, want %v", tried, want)
	}
}
