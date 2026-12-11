package main

// Guest-native image injection for nested Kubernetes containers (k3s and kind):
// streams OCI/Docker image archives directly from Micropod's local containerd
// content store into a running privileged container's `ctr images import -`
// stdin inside the Linux VM — zero bytes cross vsock to macOS.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"path"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	leases "github.com/containerd/containerd/api/services/leases/v1"
	"github.com/containerd/containerd/images/archive"
	"github.com/containerd/platforms"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func init() {
	extraRoutes = append(extraRoutes, func(s *dockerEngine, w http.ResponseWriter, r *http.Request, method, p string) (bool, error) {
		if method != http.MethodPost {
			return false, nil
		}
		if p == "micropod/containers/import-image" {
			return true, s.importImagesIntoContainers(w, r)
		}
		if !strings.HasPrefix(p, "micropod/containers/") || !strings.HasSuffix(p, "/import-image") {
			return false, nil
		}
		id := strings.TrimSuffix(strings.TrimPrefix(p, "micropod/containers/"), "/import-image")
		if id == "" || strings.Contains(id, "/") {
			return false, nil
		}
		return true, s.importImagesIntoContainer(w, r, id)
	})
}

var validCtrNamespace = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

type containerImageImportRequest struct {
	Containers []string `json:"containers,omitempty"`
	Images     []string `json:"images"`
	Socket     string   `json:"socket,omitempty"`
	Namespace  string   `json:"namespace,omitempty"`
}

type containerImageImportResponse struct {
	Images     []string `json:"images"`
	Bytes      int64    `json:"bytes"`
	DurationMS int64    `json:"duration_ms"`
	Output     string   `json:"output,omitempty"`
}

func validateContainerImageImport(req *containerImageImportRequest) error {
	if len(req.Images) == 0 {
		return fail(http.StatusBadRequest, "import-image requires at least one image reference")
	}
	for _, ref := range req.Images {
		if strings.TrimSpace(ref) == "" {
			return fail(http.StatusBadRequest, "import-image received an empty image reference")
		}
	}
	if req.Socket == "" {
		req.Socket = "/run/k3s/containerd/containerd.sock"
	}
	cleaned := path.Clean(req.Socket)
	if cleaned != req.Socket || (!strings.HasPrefix(cleaned, "/run/") && !strings.HasPrefix(cleaned, "/var/run/")) {
		return fail(http.StatusBadRequest, "import-image socket must be a clean path under /run/ or /var/run/")
	}
	if req.Namespace == "" {
		req.Namespace = "k8s.io"
	}
	if !validCtrNamespace.MatchString(req.Namespace) {
		return fail(http.StatusBadRequest, "import-image namespace is invalid")
	}
	return nil
}

type countingWriter struct {
	w io.Writer
	n atomic.Int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n.Add(int64(n))
	return n, err
}

// fanoutWriters writes each chunk to all still-active node pipes so one node
// closing early (e.g. after reading the tar EOF trailer or failing) never
// truncates the archive stream for healthy sibling nodes.
type fanoutWriters struct {
	writers []io.Writer
	closed  []bool
}

func (f *fanoutWriters) Write(p []byte) (int, error) {
	if len(f.closed) != len(f.writers) {
		f.closed = make([]bool, len(f.writers))
	}
	active := 0
	var lastErr error
	for i, w := range f.writers {
		if f.closed[i] {
			continue
		}
		n, err := w.Write(p)
		if err != nil {
			f.closed[i] = true
			lastErr = err
			continue
		}
		if n != len(p) {
			f.closed[i] = true
			lastErr = io.ErrShortWrite
			continue
		}
		active++
	}
	if active == 0 {
		if lastErr == nil {
			lastErr = io.ErrClosedPipe
		}
		return 0, lastErr
	}
	return len(p), nil
}

func (s *dockerEngine) importImagesIntoContainer(w http.ResponseWriter, r *http.Request, key string) error {
	if !cacheOriginOf(r.Context()).hostFacing {
		return fail(http.StatusForbidden, "only the machine's own socket may inject images into a container")
	}
	body, err := readBody(w, r)
	if err != nil {
		return err
	}
	var req containerImageImportRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return fail(http.StatusBadRequest, "invalid import-image request body: "+err.Error())
	}
	if err := validateContainerImageImport(&req); err != nil {
		return err
	}
	c, err := s.lookupFor(r.Context(), key)
	if err != nil {
		return err
	}
	s.mu.Lock()
	privileged := c.Config.HostConfig.Privileged
	running := c.Phase == "running" && c.RuntimeID != ""
	runtimeID := c.RuntimeID
	s.mu.Unlock()
	if !privileged {
		return fail(http.StatusBadRequest, "import-image is only supported for privileged containers")
	}
	if !running {
		return fail(http.StatusConflict, "container is not running")
	}
	if s.node.content == nil || s.node.leases == nil || s.node.execTasks == nil || s.node.containers == nil {
		return fail(http.StatusServiceUnavailable, "in-guest image import is unavailable")
	}

	begin := time.Now()
	ctx := r.Context()
	storeCtx := imageMetadataContext(ctx)
	leaseID := "mp-image-inject-" + engineID()
	leaseCtx, stop := context.WithTimeout(storeCtx, 5*time.Second)
	_, err = s.node.leases.Create(leaseCtx, &leases.CreateRequest{ID: leaseID, Labels: map[string]string{
		"containerd.io/gc.expire": time.Now().UTC().Add(dockerImageExportLeaseLifetime).Format(time.RFC3339),
	}})
	stop()
	if err != nil {
		return fmt.Errorf("create image inject lease: %w", err)
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(storeCtx), 5*time.Second)
		defer cancel()
		if _, err := s.node.leases.Delete(cleanupCtx, &leases.DeleteRequest{ID: leaseID}); err != nil && status.Code(err) != codes.NotFound {
			log.Printf("image inject lease cleanup failed (%s)", status.Code(err))
		}
	}()

	options, err := s.imageExportOptions(ctx, req.Images, leaseID)
	if err != nil {
		return err
	}
	options = append(options,
		archive.WithPlatform(platforms.Ordered(
			ocispec.Platform{OS: "linux", Architecture: "arm64"},
			ocispec.Platform{OS: "linux", Architecture: "amd64"},
		)),
		archive.WithSkipNonDistributableBlobs(),
	)

	execID := engineID()
	e := &dockerExec{
		container: c,
		target:    runtimeID,
		cmd:       []string{"ctr", "--address", req.Socket, "-n", req.Namespace, "images", "import", "-"},
		stdin:     true,
		stdout:    true,
		stderr:    true,
	}
	execCtx, cancelExec := context.WithTimeout(dockerExecContext(ctx), 10*time.Minute)
	defer cancelExec()

	p, _, err := s.startNativeTaskExec(execCtx, execID, e, nil, true)
	if err != nil {
		if p != nil {
			p.cancelWait()
			p.delete(true)
			p.pipes.close()
		}
		return fmt.Errorf("start in-container ctr import: %w", err)
	}
	defer p.pipes.close()
	defer p.cancelWait()

	// Drain stdout and stderr concurrently so ctr never blocks on pipe buffers.
	var outBuf bytes.Buffer
	var outMu sync.Mutex
	var outWG sync.WaitGroup
	drain := func(f io.Reader) {
		if f == nil {
			return
		}
		outWG.Add(1)
		go func() {
			defer outWG.Done()
			buf := make([]byte, 32<<10)
			for {
				n, rErr := f.Read(buf)
				if n > 0 {
					outMu.Lock()
					if outBuf.Len() < 64<<10 {
						outBuf.Write(buf[:n])
					}
					outMu.Unlock()
				}
				if rErr != nil {
					return
				}
			}
		}()
	}
	drain(p.pipes.stdout)
	drain(p.pipes.stderr)

	// Export archive directly from local containerd blobs into the exec's stdin FIFO.
	store := s.exportContentProvider()
	counter := &countingWriter{w: p.pipes.stdin}
	bufWriter := bufio.NewWriterSize(counter, dockerExecCopyBufSize)
	exportCtx, cancelExport := context.WithCancel(storeCtx)
	defer cancelExport()
	exportErrCh := make(chan error, 1)
	go func() {
		exportErr := archive.Export(exportCtx, store, bufWriter, options...)
		if exportErr == nil {
			exportErr = bufWriter.Flush()
		}
		p.closeStdin()
		exportErrCh <- exportErr
	}()

	exit := <-p.exits
	cancelExport()
	exportErr := <-exportErrCh
	p.delete(exit.err != nil)
	// Close stdout/stderr readers once the process is gone if EOF didn't arrive yet.
	doneDrain := make(chan struct{})
	go func() {
		outWG.Wait()
		close(doneDrain)
	}()
	select {
	case <-doneDrain:
	case <-time.After(2 * time.Second):
		if p.pipes.stdout != nil {
			_ = p.pipes.stdout.Close()
		}
		if p.pipes.stderr != nil {
			_ = p.pipes.stderr.Close()
		}
		<-doneDrain
	}

	output := strings.TrimSpace(outBuf.String())
	if exit.err != nil {
		return fmt.Errorf("wait for ctr import: %w", exit.err)
	}
	if exportErr != nil && !errors.Is(exportErr, io.ErrClosedPipe) {
		return fmt.Errorf("export image archive for import: %w (ctr output: %s)", exportErr, output)
	}
	if exit.code != 0 {
		return fail(http.StatusBadGateway, fmt.Sprintf("ctr images import exited with status %d: %s", exit.code, output))
	}

	writeJSON(w, http.StatusOK, containerImageImportResponse{
		Images:     req.Images,
		Bytes:      counter.n.Load(),
		DurationMS: time.Since(begin).Milliseconds(),
		Output:     output,
	})
	return nil
}

// importImagesIntoContainers serves POST /micropod/containers/import-image:
// exports the requested images ONCE from local containerd blobs and fans the
// archive stream out to all target privileged containers concurrently via
// parallel buffered pipe writers (eliminates N× redundant tar serialization
// when loading images into multi-node kind / micropod kind clusters).
func (s *dockerEngine) importImagesIntoContainers(w http.ResponseWriter, r *http.Request) error {
	if !cacheOriginOf(r.Context()).hostFacing {
		return fail(http.StatusForbidden, "only the machine's own socket may inject images into a container")
	}
	body, err := readBody(w, r)
	if err != nil {
		return err
	}
	var req containerImageImportRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return fail(http.StatusBadRequest, "invalid import-image request body: "+err.Error())
	}
	if len(req.Containers) == 0 {
		return fail(http.StatusBadRequest, "import-image requires at least one container ID")
	}
	if err := validateContainerImageImport(&req); err != nil {
		return err
	}
	if s.node.content == nil || s.node.leases == nil || s.node.execTasks == nil || s.node.containers == nil {
		return fail(http.StatusServiceUnavailable, "in-guest image import is unavailable")
	}

	type targetNode struct {
		key       string
		container *dockerContainer
		runtimeID string
		proc      *nativeDockerExec
		outBuf    bytes.Buffer
		outMu     sync.Mutex
		outWG     sync.WaitGroup
		pipeR     *io.PipeReader
		pipeW     *io.PipeWriter
		copyDone  chan error
	}
	targets := make([]*targetNode, 0, len(req.Containers))
	for _, key := range req.Containers {
		c, err := s.lookupFor(r.Context(), key)
		if err != nil {
			return err
		}
		s.mu.Lock()
		privileged := c.Config.HostConfig.Privileged
		running := c.Phase == "running" && c.RuntimeID != ""
		runtimeID := c.RuntimeID
		s.mu.Unlock()
		if !privileged {
			return fail(http.StatusBadRequest, "import-image is only supported for privileged containers")
		}
		if !running {
			return fail(http.StatusConflict, "container is not running: "+key)
		}
		targets = append(targets, &targetNode{key: key, container: c, runtimeID: runtimeID})
	}

	begin := time.Now()
	ctx := r.Context()
	storeCtx := imageMetadataContext(ctx)
	leaseID := "mp-image-inject-" + engineID()
	leaseCtx, stop := context.WithTimeout(storeCtx, 5*time.Second)
	_, err = s.node.leases.Create(leaseCtx, &leases.CreateRequest{ID: leaseID, Labels: map[string]string{
		"containerd.io/gc.expire": time.Now().UTC().Add(dockerImageExportLeaseLifetime).Format(time.RFC3339),
	}})
	stop()
	if err != nil {
		return fmt.Errorf("create image inject lease: %w", err)
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(storeCtx), 5*time.Second)
		defer cancel()
		if _, err := s.node.leases.Delete(cleanupCtx, &leases.DeleteRequest{ID: leaseID}); err != nil && status.Code(err) != codes.NotFound {
			log.Printf("image inject lease cleanup failed (%s)", status.Code(err))
		}
	}()

	options, err := s.imageExportOptions(ctx, req.Images, leaseID)
	if err != nil {
		return err
	}
	options = append(options,
		archive.WithPlatform(platforms.Ordered(
			ocispec.Platform{OS: "linux", Architecture: "arm64"},
			ocispec.Platform{OS: "linux", Architecture: "amd64"},
		)),
		archive.WithSkipNonDistributableBlobs(),
	)

	execCtx, cancelExec := context.WithTimeout(dockerExecContext(ctx), 10*time.Minute)
	defer cancelExec()

	// Start all ctr import execs concurrently.
	var startWG sync.WaitGroup
	startErrs := make([]error, len(targets))
	for i, t := range targets {
		startWG.Add(1)
		go func(idx int, tn *targetNode) {
			defer startWG.Done()
			e := &dockerExec{
				container: tn.container,
				target:    tn.runtimeID,
				cmd:       []string{"ctr", "--address", req.Socket, "-n", req.Namespace, "images", "import", "-"},
				stdin:     true,
				stdout:    true,
				stderr:    true,
			}
			p, _, err := s.startNativeTaskExec(execCtx, engineID(), e, nil, true)
			if err != nil {
				if p != nil {
					p.cancelWait()
					p.delete(true)
					p.pipes.close()
				}
				startErrs[idx] = fmt.Errorf("start in-container ctr import (%s): %w", tn.key, err)
				return
			}
			tn.proc = p
		}(i, t)
	}
	startWG.Wait()
	defer func() {
		for _, tn := range targets {
			if tn.proc != nil {
				tn.proc.cancelWait()
				tn.proc.pipes.close()
			}
		}
	}()
	for _, sErr := range startErrs {
		if sErr != nil {
			for _, tn := range targets {
				if tn.proc != nil {
					tn.proc.delete(true)
				}
			}
			return sErr
		}
	}

	// Drain stdout/stderr and attach a buffered async feeder goroutine per node so
	// one slow node never stalls the single archive.Export fan-out.
	writers := make([]io.Writer, 0, len(targets))
	for _, tn := range targets {
		drain := func(f io.Reader) {
			if f == nil {
				return
			}
			tn.outWG.Add(1)
			go func() {
				defer tn.outWG.Done()
				buf := make([]byte, 32<<10)
				for {
					n, rErr := f.Read(buf)
					if n > 0 {
						tn.outMu.Lock()
						if tn.outBuf.Len() < 64<<10 {
							tn.outBuf.Write(buf[:n])
						}
						tn.outMu.Unlock()
					}
					if rErr != nil {
						return
					}
				}
			}()
		}
		drain(tn.proc.pipes.stdout)
		drain(tn.proc.pipes.stderr)

		pr, pw := io.Pipe()
		tn.pipeR, tn.pipeW = pr, pw
		tn.copyDone = make(chan error, 1)
		go func(n *targetNode) {
			bw := bufio.NewWriterSize(n.proc.pipes.stdin, dockerExecCopyBufSize)
			bufPtr := dockerExecBufPool.Get().(*[]byte)
			_, cErr := io.CopyBuffer(bw, n.pipeR, *bufPtr)
			dockerExecBufPool.Put(bufPtr)
			if cErr == nil {
				cErr = bw.Flush()
			}
			_ = n.pipeR.Close()
			n.proc.closeStdin()
			n.copyDone <- cErr
		}(tn)
		writers = append(writers, pw)
	}

	store := s.exportContentProvider()
	fanOut := &fanoutWriters{writers: writers}
	counter := &countingWriter{w: fanOut}
	bufWriter := bufio.NewWriterSize(counter, dockerExecCopyBufSize)
	exportCtx, cancelExport := context.WithCancel(storeCtx)
	defer cancelExport()
	exportErrCh := make(chan error, 1)
	go func() {
		exportErr := archive.Export(exportCtx, store, bufWriter, options...)
		if exportErr == nil {
			exportErr = bufWriter.Flush()
		}
		for _, tn := range targets {
			_ = tn.pipeW.CloseWithError(exportErr)
		}
		exportErrCh <- exportErr
	}()

	var waitWG sync.WaitGroup
	nodeErrs := make([]error, len(targets))
	for i, tn := range targets {
		waitWG.Add(1)
		go func(idx int, n *targetNode) {
			defer waitWG.Done()
			exit := <-n.proc.exits
			n.proc.delete(exit.err != nil)
			if exit.err != nil || exit.code != 0 {
				_ = n.pipeR.CloseWithError(io.ErrClosedPipe)
			}
			<-n.copyDone
			doneDrain := make(chan struct{})
			go func() {
				n.outWG.Wait()
				close(doneDrain)
			}()
			select {
			case <-doneDrain:
			case <-time.After(2 * time.Second):
				if n.proc.pipes.stdout != nil {
					_ = n.proc.pipes.stdout.Close()
				}
				if n.proc.pipes.stderr != nil {
					_ = n.proc.pipes.stderr.Close()
				}
				<-doneDrain
			}
			out := strings.TrimSpace(n.outBuf.String())
			if exit.err != nil {
				nodeErrs[idx] = fmt.Errorf("wait for ctr import (%s): %w", n.key, exit.err)
			} else if exit.code != 0 {
				nodeErrs[idx] = fail(http.StatusBadGateway, fmt.Sprintf("ctr images import (%s) exited with status %d: %s", n.key, exit.code, out))
			}
		}(i, tn)
	}
	waitWG.Wait()
	cancelExport()
	exportErr := <-exportErrCh

	for _, nErr := range nodeErrs {
		if nErr != nil {
			return nErr
		}
	}
	if exportErr != nil && !errors.Is(exportErr, io.ErrClosedPipe) {
		return fmt.Errorf("export image archive for batch import: %w", exportErr)
	}

	writeJSON(w, http.StatusOK, containerImageImportResponse{
		Images:     req.Images,
		Bytes:      counter.n.Load(),
		DurationMS: time.Since(begin).Milliseconds(),
	})
	return nil
}
