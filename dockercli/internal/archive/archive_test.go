package archive

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestADirectoryRoundTripsUnderANewName(t *testing.T) {
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "d", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "d", "sub", "f"), []byte("hi"), 0o640); err != nil {
		t.Fatal(err)
	}
	info, err := SourceInfo(filepath.Join(src, "d"), false)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := Tar(info)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "copy")
	if err := CopyTo(stream, info, dst); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dst, "sub", "f"))
	if err != nil || string(data) != "hi" {
		t.Fatalf("%q %v", data, err)
	}
	if fi, _ := os.Stat(filepath.Join(dst, "sub", "f")); fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v", fi.Mode())
	}
}

func TestAnEntryThatLeavesTheDestinationIsRefused(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "../escape", Typeflag: tar.TypeReg, Size: 1, Mode: 0o644})
	_, _ = tw.Write([]byte("x"))
	_ = tw.Close()
	dir := t.TempDir()
	if err := Untar(&buf, dir); err == nil || !strings.Contains(err.Error(), "leaves the destination") {
		t.Fatalf("%v", err)
	}
	buf.Reset()
	tw = tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "../../etc"})
	_ = tw.Close()
	if err := Untar(&buf, dir); err == nil {
		t.Fatal("a symlink out of the destination is refused")
	}
}

func TestADirectoryIsNeverReplacedByAFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "x", Typeflag: tar.TypeReg, Size: 0, Mode: 0o644})
	_ = tw.Close()
	if err := Untar(&buf, dir); err == nil || !strings.Contains(err.Error(), "cannot overwrite directory") {
		t.Fatalf("%v", err)
	}
}
