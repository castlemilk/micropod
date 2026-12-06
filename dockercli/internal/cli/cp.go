package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/spf13/cobra"

	"github.com/castlemilk/micropod/dockercli/internal/archive"
	"github.com/castlemilk/micropod/dockercli/internal/engine"
	"github.com/castlemilk/micropod/dockercli/internal/stream"
)

// pathStat is the engine's X-Docker-Container-Path-Stat.
type pathStat struct {
	Name       string      `json:"name"`
	Size       int64       `json:"size"`
	Mode       os.FileMode `json:"mode"`
	LinkTarget string      `json:"linkTarget"`
}

func decodePathStat(h http.Header) (pathStat, error) {
	var st pathStat
	dec := json.NewDecoder(base64.NewDecoder(base64.StdEncoding, strings.NewReader(h.Get("X-Docker-Container-Path-Stat"))))
	if err := dec.Decode(&st); err != nil {
		return st, fmt.Errorf("unable to decode container path stat header: %s", err)
	}
	return st, nil
}

// statPath is HEAD /containers/{id}/archive.
func statPath(ctx context.Context, client *engine.Client, ctr, p string) (pathStat, error) {
	q := url.Values{}
	q.Set("path", filepath.ToSlash(p))
	resp, err := client.Request(ctx, "HEAD", "/containers/"+ctr+"/archive", q, nil, nil)
	if err != nil {
		return pathStat{}, err
	}
	defer resp.Body.Close()
	return decodePathStat(resp.Header)
}

// countReader counts what passes through.
type countReader struct {
	io.ReadCloser
	n *int64
}

func (r *countReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	atomic.AddInt64(r.n, int64(n))
	return n, err
}

func splitCpArg(arg string) (ctr, p string) {
	if filepath.IsAbs(arg) || strings.HasPrefix(arg, string(os.PathSeparator)) {
		return "", arg
	}
	ctr, p, ok := strings.Cut(arg, ":")
	if !ok || strings.HasPrefix(ctr, ".") {
		return "", arg
	}
	return ctr, p
}

func copySummary(content, transferred int64, dest string) string {
	if content != transferred {
		return fmt.Sprintf("Successfully copied %s (transferred %s) to %s\n", humanSize(content), humanSize(transferred), dest)
	}
	return fmt.Sprintf("Successfully copied %s to %s\n", humanSize(content), dest)
}

func (c *CLI) cpCommand(name string) *cobra.Command {
	var followLink, copyUIDGID, quiet bool
	cmd := &cobra.Command{
		Use: name + ` [OPTIONS] CONTAINER:SRC_PATH DEST_PATH|-
	docker cp [OPTIONS] SRC_PATH|- CONTAINER:DEST_PATH`,
		Short: "Copy files/folders between a container and the local filesystem",
		Args:  exactly(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if args[0] == "" {
				return errors.New("source can not be empty")
			}
			if args[1] == "" {
				return errors.New("destination can not be empty")
			}
			if !cmd.Flags().Changed("quiet") {
				quiet = !stream.IsTerminal(c.streams.Out)
			}
			srcCtr, srcPath := splitCpArg(args[0])
			dstCtr, dstPath := splitCpArg(args[1])
			switch {
			case srcCtr != "" && dstCtr != "":
				return errors.New("copying between containers is not supported")
			case srcCtr == "" && dstCtr == "":
				return errors.New("must specify at least one container source")
			}
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			if srcCtr != "" {
				return c.copyFrom(ctx, client, srcCtr, srcPath, dstPath, followLink, quiet)
			}
			return c.copyTo(ctx, client, dstCtr, srcPath, dstPath, followLink, copyUIDGID, quiet)
		},
	}
	fl := cmd.Flags()
	fl.BoolVarP(&followLink, "follow-link", "L", false, "Always follow symlinks in SRC_PATH")
	fl.BoolVarP(&copyUIDGID, "archive", "a", false, "Archive mode (copy all uid/gid information)")
	fl.BoolVarP(&quiet, "quiet", "q", false, "Suppress progress output during copy. Progress output is automatically suppressed if no terminal is attached")
	return cmd
}

func resolveLocal(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return archive.PreserveTrailing(abs, p), nil
}

func validateOutputPath(p string) error {
	dir := filepath.Dir(filepath.Clean(p))
	if dir != "" && dir != "." {
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			return fmt.Errorf("invalid output path: directory %q does not exist", dir)
		}
	}
	if fi, err := os.Stat(p); !os.IsNotExist(err) {
		if err != nil {
			return err
		}
		if fi.Mode().IsDir() || fi.Mode().IsRegular() {
			return nil
		}
		if err := fileModeError(fi.Mode()); err != nil {
			return fmt.Errorf("invalid output path: %q must be a directory or a regular file: %w", p, err)
		}
	}
	return nil
}

func fileModeError(m os.FileMode) error {
	switch {
	case m&os.ModeDevice != 0:
		return errors.New("got a device")
	case m&os.ModeIrregular != 0:
		return errors.New("got an irregular file")
	}
	return nil
}

func (c *CLI) copyFrom(ctx context.Context, client *engine.Client, ctr, srcPath, dstPath string, followLink, quiet bool) error {
	var err error
	if dstPath != "-" {
		if dstPath, err = resolveLocal(dstPath); err != nil {
			return err
		}
	}
	if err := validateOutputPath(dstPath); err != nil {
		return err
	}
	var rebase string
	if followLink {
		if st, err := statPath(ctx, client, ctr, srcPath); err == nil && st.Mode&os.ModeSymlink != 0 {
			target := st.LinkTarget
			if !filepath.IsAbs(target) {
				parent, _ := archive.Split(srcPath)
				target = filepath.Join(parent, target)
			}
			srcPath, rebase = archive.RebaseName(srcPath, target)
		}
	}
	q := url.Values{}
	q.Set("path", filepath.ToSlash(srcPath))
	resp, err := client.Request(ctx, "GET", "/containers/"+ctr+"/archive", q, nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	st, err := decodePathStat(resp.Header)
	if err != nil {
		return fmt.Errorf("unable to get resource stat from response: %s", err)
	}
	if dstPath == "-" {
		_, err := io.Copy(c.streams.Out, resp.Body)
		return err
	}
	var copied int64
	var content io.ReadCloser = resp.Body
	if !quiet {
		content = &countReader{ReadCloser: content, n: &copied}
	}
	src := archive.Info{Path: srcPath, Exists: true, IsDir: st.Mode.IsDir(), RebaseName: rebase}
	if rebase != "" {
		_, base := archive.Split(srcPath)
		content = archive.Rebase(content, base, rebase)
	}
	if err := archive.CopyTo(content, src, dstPath); err != nil {
		return err
	}
	if !quiet {
		reported := copied
		if !st.Mode.IsDir() {
			reported = st.Size
		}
		fmt.Fprint(c.streams.Err, copySummary(reported, copied, dstPath))
	}
	return nil
}

func localContentSize(p string) (int64, error) {
	fi, err := os.Lstat(p)
	if err != nil {
		return -1, err
	}
	if !fi.IsDir() {
		if fi.Mode().IsRegular() {
			return fi.Size(), nil
		}
		return 0, nil
	}
	var total int64
	err = filepath.WalkDir(p, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			total += info.Size()
		}
		return nil
	})
	return total, err
}

func (c *CLI) copyTo(ctx context.Context, client *engine.Client, ctr, srcPath, dstPath string, followLink, copyUIDGID,
	quiet bool) error {
	if srcPath != "-" {
		p, err := resolveLocal(srcPath)
		if err != nil {
			return err
		}
		srcPath = p
	}
	dst := archive.Info{Path: dstPath}
	if st, err := statPath(ctx, client, ctr, dstPath); err == nil {
		if st.Mode&os.ModeSymlink != 0 {
			target := st.LinkTarget
			if !filepath.IsAbs(target) {
				parent, _ := archive.Split(dstPath)
				target = filepath.Join(parent, target)
			}
			dst.Path = target
			st, err = statPath(ctx, client, ctr, target)
		}
		if err == nil {
			if err := fileModeError(st.Mode); err != nil {
				return fmt.Errorf(`destination "%s:%s" must be a directory or a regular file: %w`, ctr, dstPath, err)
			}
			dst.Exists, dst.IsDir = true, st.Mode.IsDir()
		}
	}
	var (
		content      io.ReadCloser
		resolvedDst  string
		copied, size int64
		sizeErr      error
	)
	if srcPath == "-" {
		content = io.NopCloser(c.streams.In)
		resolvedDst = dst.Path
		sizeErr = errors.New("content size not available for stdin")
		if !dst.IsDir {
			return fmt.Errorf(`destination "%s:%s" must be a directory`, ctr, dstPath)
		}
	} else {
		src, err := archive.SourceInfo(srcPath, followLink)
		if err != nil {
			return err
		}
		size, sizeErr = localContentSize(src.Path)
		tarred, err := archive.Tar(src)
		if err != nil {
			return err
		}
		defer tarred.Close()
		dir, prepared, err := archive.Prepare(tarred, src, dst)
		if err != nil {
			return err
		}
		defer prepared.Close()
		resolvedDst, content = dir, prepared
		if !quiet {
			content = &countReader{ReadCloser: content, n: &copied}
		}
	}
	q := url.Values{}
	q.Set("path", filepath.ToSlash(resolvedDst))
	q.Set("noOverwriteDirNonDir", "true")
	if copyUIDGID {
		q.Set("copyUIDGID", "true")
	}
	resp, err := client.Request(ctx, "PUT", "/containers/"+ctr+"/archive", q, content,
		http.Header{"Content-Type": {"application/x-tar"}})
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if !quiet {
		reported := copied
		if sizeErr == nil {
			reported = size
		}
		fmt.Fprint(c.streams.Err, copySummary(reported, copied, ctr+":"+dst.Path))
	}
	return nil
}
