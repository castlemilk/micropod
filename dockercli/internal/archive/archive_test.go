package archive

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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

// entry is one header (and its content) of a hostile archive.
type entry struct {
	name, link, body string
	kind             byte
	mode             int64
}

func archive(t *testing.T, entries ...entry) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		if err := tw.WriteHeader(&tar.Header{Name: e.name, Linkname: e.link, Typeflag: e.kind, Mode: mode,
			Size: int64(len(e.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf
}

// Archives that try to write outside the destination through a symbolic
// link (one they make, or one already there) or a hard link: each is
// refused, and nothing outside the destination is written or linked.
func TestHostileArchivesWriteNothingOutsideTheDestination(t *testing.T) {
	for _, tc := range []struct {
		name    string
		entries func(outside string) []entry
		before  func(t *testing.T, dst, outside string)
		err     string
	}{
		{name: "an absolute symlink, then a file through it", entries: func(outside string) []entry {
			return []entry{{name: "x", kind: tar.TypeSymlink, link: outside}, {name: "x/.zshrc", kind: tar.TypeReg, body: "owned"}}
		}, err: "x is a symbolic link, which cp does not write through"},
		{name: "a relative symlink up and out, then a file through it", entries: func(outside string) []entry {
			return []entry{{name: "a/b", kind: tar.TypeSymlink, link: "../../../../../../../../../.."}, {name: "a/b/x", kind: tar.TypeReg, body: "owned"}}
		}, err: "leaves the destination"},
		{name: "a symlink to a directory inside, then a file through it", entries: func(outside string) []entry {
			return []entry{{name: "real/", kind: tar.TypeDir, mode: 0o755}, {name: "alias", kind: tar.TypeSymlink, link: "real"},
				{name: "alias/f", kind: tar.TypeReg, body: "x"}}
		}, err: "alias is a symbolic link"},
		{name: "a symlink already in the destination, then a file through it", before: func(t *testing.T, dst, outside string) {
			if err := os.Symlink(outside, filepath.Join(dst, "cfg")); err != nil {
				t.Fatal(err)
			}
		}, entries: func(outside string) []entry {
			return []entry{{name: "cfg/.zshrc", kind: tar.TypeReg, body: "owned"}}
		}, err: "cfg is a symbolic link"},
		{name: "a hard link out of the destination", entries: func(outside string) []entry {
			return []entry{{name: "h", kind: tar.TypeLink, link: "../../../../../../../../.." + outside + "/secret"}}
		}, err: "leaves the destination"},
		{name: "a hard link through a symlink the archive made", entries: func(outside string) []entry {
			return []entry{{name: "d", kind: tar.TypeSymlink, link: outside}, {name: "h", kind: tar.TypeLink, link: "d/secret"}}
		}, err: "d is a symbolic link"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outside := t.TempDir()
			if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}
			dst := t.TempDir()
			if tc.before != nil {
				tc.before(t, dst, outside)
			}
			err := Untar(archive(t, tc.entries(outside)...), dst)
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("error %v, want one saying %q", err, tc.err)
			}
			names, _ := os.ReadDir(outside)
			if len(names) != 1 || names[0].Name() != "secret" {
				t.Fatalf("the destination's outside holds %v", names)
			}
			var st syscall.Stat_t
			if err := syscall.Stat(filepath.Join(outside, "secret"), &st); err != nil || st.Nlink != 1 {
				t.Fatalf("the outside file was linked: %d links, %v", st.Nlink, err)
			}
			if data, _ := os.ReadFile(filepath.Join(outside, "secret")); string(data) != "keep" {
				t.Fatalf("the outside file was written: %q", data)
			}
		})
	}
}

// A file entry named as a symlink already there replaces the link; it
// never writes to what the link points at.
func TestAFileReplacesASymlinkRatherThanWritingThroughIt(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	if err := Untar(archive(t, entry{name: "x", kind: tar.TypeSymlink, link: outside},
		entry{name: "x", kind: tar.TypeReg, body: "new"}), dst); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(outside); string(data) != "keep" {
		t.Fatalf("the link's target was written: %q", data)
	}
	if fi, err := os.Lstat(filepath.Join(dst, "x")); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("x is %v, %v; want a file", fi, err)
	}
}

// Setuid and setgid bits are not kept (docker 29.10.1's cp keeps them); a
// directory's sticky bit is. A hard link inside the destination works.
func TestSetuidAndSetgidAreNotKept(t *testing.T) {
	dst := t.TempDir()
	if err := Untar(archive(t,
		entry{name: "d/", kind: tar.TypeDir, mode: 0o2755},
		entry{name: "d/suid", kind: tar.TypeReg, mode: 0o4755, body: "x"},
		entry{name: "d/sgid", kind: tar.TypeReg, mode: 0o2711, body: "y"},
		entry{name: "d/tmp/", kind: tar.TypeDir, mode: 0o1777},
		entry{name: "d/again", kind: tar.TypeLink, link: "d/suid"},
	), dst); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]os.FileMode{
		"d": os.ModeDir | 0o755, "d/suid": 0o755, "d/sgid": 0o711, "d/tmp": os.ModeDir | os.ModeSticky | 0o777,
		"d/again": 0o755,
	} {
		fi, err := os.Lstat(filepath.Join(dst, name))
		if err != nil || fi.Mode() != want {
			t.Errorf("%s: %v %v, want %v", name, fi.Mode(), err, want)
		}
	}
}
