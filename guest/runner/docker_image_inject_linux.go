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
		if method != http.MethodPost || !strings.HasPrefix(p, "micropod/containers/") || !strings.HasSuffix(p, "/import-image") {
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
	Images    []string `json:"images"`
	Socket    string   `json:"socket,omitempty"`
	Namespace string   `json:"namespace,omitempty"`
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
		archive.WithPlatform(platforms.Ordered(ocispec.Platform{OS: "linux", Architecture: "arm64"})),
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
