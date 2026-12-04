package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"golang.org/x/sys/unix"
)

type volumeInfo struct {
	Name, Driver, Scope, Mountpoint, CreatedAt string
	Labels                                     map[string]string
	// createdBy is the container whose delegated socket created the volume
	// ("" for the host's); it is kept in the volume's metadata, not shown.
	createdBy string
}

// volumeStore holds the volumes/ and volume-meta/ directories; a variable only
// so tests can point it at a temporary directory.
var volumeStore = engineRoot

func volumePath(name string) string { return filepath.Join(volumeStore, "volumes", name) }
func volumeMeta(name string) string { return filepath.Join(volumeStore, "volume-meta", name+".json") }
func inspectVolume(name string) (volumeInfo, error) {
	v := volumeInfo{Name: name, Driver: "local", Scope: "local", Mountpoint: volumePath(name), Labels: map[string]string{}}
	i, err := os.Stat(volumePath(name))
	if err != nil {
		return v, err
	}
	if !i.IsDir() {
		return v, errors.New("invalid volume directory")
	}
	if path, shared := sharedCachePath(name); shared {
		v.Mountpoint = path
	}
	b, err := os.ReadFile(volumeMeta(name))
	if errors.Is(err, os.ErrNotExist) {
		v.CreatedAt = formatTime(i.ModTime())
		return v, nil
	}
	if err != nil {
		return v, err
	}
	var metadata volumeMetadata
	if err := json.Unmarshal(b, &metadata); err != nil {
		return v, err
	}
	v.CreatedAt = metadata.CreatedAt
	v.Labels = metadata.Labels
	v.createdBy = metadata.CreatedBy
	return v, nil
}

type volumeMetadata struct {
	CreatedAt string
	Labels    map[string]string
	CreatedBy string `json:",omitempty"`
}

// Called under the engine lock. Existing named volumes keep their original labels.
// A new volume is durable when this returns: an answered create survives a
// crash, with its labels.
func ensureVolume(name string, labels map[string]string) error {
	return ensureVolumeBy(name, labels, "")
}

// ensureVolumeBy is ensureVolume recording the delegated socket's owner that
// created the volume (volumeInfo.createdBy); an existing volume keeps its own.
func ensureVolumeBy(name string, labels map[string]string, creator string) error {
	created, err := ensureVolumeNoSyncLocked(name, labels, creator)
	if err != nil || !created {
		return err
	}
	if err := syncVolumeNames(); err != nil {
		os.Remove(volumeMeta(name))
		os.Remove(volumePath(name))
		return err
	}
	return nil
}

// ensureVolumeNoSyncLocked creates the volume directory and metadata file
// without syncing the parent directories yet; callers that hold s.mu can
// release s.mu before calling syncVolumeNames so disk fsyncs never stall
// unrelated engine requests.
func ensureVolumeNoSyncLocked(name string, labels map[string]string, creator string) (bool, error) {
	if err := os.Mkdir(volumePath(name), 0755); err != nil {
		if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		return false, err
	}
	// Explicit: the engine inherited umask 077 before it set 022, and a 0700
	// volume is unusable by a non-root container user.
	if err := os.Chmod(volumePath(name), 0755); err != nil {
		os.Remove(volumePath(name))
		return false, err
	}
	metadata := volumeMetadata{formatTime(time.Now()), labels, creator}
	b, err := json.Marshal(metadata)
	if err == nil {
		// Out on the disk before the rename: a crash never leaves an empty
		// metadata file (writeOut).
		err = writeFileOut(volumeMeta(name)+".tmp", b, 0600)
	}
	if err == nil {
		err = os.Rename(volumeMeta(name)+".tmp", volumeMeta(name))
	}
	if err != nil {
		os.Remove(volumeMeta(name))
		os.Remove(volumePath(name))
		return false, err
	}
	return true, nil
}

// volumeInUse also counts auto-attached stores: the legacy alias
// micropod-ci-scoped-<scope>-<kind> is in use while any container's plan binds
// that scope (the /micropod/cache bind exposes every kind) or that kind.
func (s *dockerEngine) volumeInUse(name string) bool {
	scope, kind, alias := legacyCacheVolume(name)
	for _, c := range s.containers {
		mounts, _ := c.Config.mounts()
		for _, m := range mounts {
			if m.Type == "volume" && m.Source == name {
				return true
			}
		}
		if p := c.Cache; alias && p.attached() && p.Scope == scope {
			for _, m := range p.Mounts {
				if !m.Shim && (m.Kind == "" || m.Kind == kind) {
					return true
				}
			}
		}
	}
	return false
}
func matchesLabels(labels map[string]string, filters []string) bool {
	for _, q := range filters {
		k, v, has := strings.Cut(q, "=")
		got, ok := labels[k]
		if !ok || (has && got != v) {
			return false
		}
	}
	return true
}
func (s *dockerEngine) volumes(w http.ResponseWriter, r *http.Request, path string) error {
	root := filepath.Join(engineRoot, "volumes")
	if path == "/prune" && r.Method == "POST" {
		return s.pruneVolumes(w, r)
	}
	if path == "/create" && r.Method == "POST" {
		b, err := readBody(w, r)
		if err != nil {
			return err
		}
		var opts struct {
			Name, Driver string
			Labels       map[string]string
		}
		var raw map[string]any
		if json.Unmarshal(b, &opts) != nil || json.Unmarshal(b, &raw) != nil {
			return fail(400, "invalid volume request")
		}
		if err := supportedOptions(raw, "Name Driver Labels"); err != nil {
			return fail(400, err.Error())
		}
		if opts.Name == "" {
			opts.Name = engineID()
		}
		if !dockerName.MatchString(opts.Name) || (opts.Driver != "" && opts.Driver != "local") {
			return fail(400, "expected a local named volume")
		}
		viewer := viewerOf(r.Context())
		s.mu.Lock()
		err = s.socketOwnerGoneLocked(viewer)
		var created bool
		if err == nil {
			_, span := lifecycleStep(r.Context(), "volume.ensure")
			created, err = ensureVolumeNoSyncLocked(opts.Name, stampFamily(r.Context(), opts.Labels), viewer)
			if span != nil && err == nil {
				span.SetAttributes(attribute.Bool("micropod.volume.created", created))
			}
			endStep(span, err)
		}
		var v volumeInfo
		if err == nil {
			v, err = inspectVolume(opts.Name)
		}
		if err == nil && !s.seesVolumeLocked(viewer, v) {
			// Names are the machine's; another job's volume is not there.
			err = fail(http.StatusConflict, "a volume named "+opts.Name+" is another job's. "+ownNamesAdvice)
		} else if err == nil && viewer == "" && v.createdBy != "" {
			// The host's socket does not adopt a volume a container's socket
			// created (hostJoinLocked).
			err = fail(http.StatusConflict, "a volume named "+opts.Name+" already exists")
		}
		s.mu.Unlock()
		if err == nil && created {
			// Sync directories after releasing s.mu so disk fsyncs never block
			// concurrent API requests, while staying durable before HTTP 201.
			_, span := lifecycleStep(r.Context(), "volume.sync")
			syncErr := syncVolumeNames()
			endStep(span, syncErr)
			if syncErr != nil {
				s.mu.Lock()
				if !s.volumeInUse(opts.Name) {
					os.Remove(volumeMeta(opts.Name))
					os.Remove(volumePath(opts.Name))
				}
				s.mu.Unlock()
				return syncErr
			}
		}
		if err != nil {
			return err
		}
		writeJSON(w, 201, v)
		return nil
	}
	if path == "" && r.Method == "GET" {
		filters, err := dockerFilters(r.URL.Query().Get("filters"), "label", "name", "driver", "dangling")
		if err != nil {
			return err
		}
		viewer := viewerOf(r.Context())
		s.mu.Lock()
		entries, err := os.ReadDir(root)
		var list = []volumeInfo{}
		if err == nil {
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				var v volumeInfo
				v, err = inspectVolume(e.Name())
				if err != nil {
					break
				}
				if !s.seesVolumeLocked(viewer, v) {
					continue
				}
				match := matchesLabels(v.Labels, filters["label"])
				for k, values := range filters {
					if k == "label" || len(values) == 0 {
						continue
					}
					ok := false
					for _, value := range values {
						ok = ok || k == "name" && strings.Contains(v.Name, value) || k == "driver" && v.Driver == value || k == "dangling" && truth(value) != s.volumeInUse(v.Name)
					}
					match = match && ok
				}
				if match {
					list = append(list, v)
				}
			}
		}
		s.mu.Unlock()
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"Volumes": list, "Warnings": []string{}})
		return nil
	}
	name := strings.TrimPrefix(path, "/")
	if !dockerName.MatchString(name) {
		return fail(404, "no such volume")
	}
	viewer := viewerOf(r.Context())
	s.mu.Lock()
	v, err := inspectVolume(name)
	if err == nil && (!s.seesVolumeLocked(viewer, v) || r.Method == "DELETE" && viewer != "" && v.createdBy != viewer) {
		// Another job's, or (to remove) one this delegated socket did not create.
		err = os.ErrNotExist
	}
	if err != nil {
		s.mu.Unlock()
		if os.IsNotExist(err) {
			if r.Method == "DELETE" && truth(r.URL.Query().Get("force")) {
				w.WriteHeader(204)
				return nil
			}
			return fail(404, "no such volume")
		}
		return err
	}
	if r.Method == "GET" {
		s.mu.Unlock()
		writeJSON(w, 200, v)
		return nil
	}
	if r.Method != "DELETE" {
		s.mu.Unlock()
		return fail(501, "unsupported volume operation")
	}
	data, err := s.removeVolumeLocked(name)
	s.mu.Unlock()
	if err == nil {
		// Durable before the answer, as the create is: a crash never brings an
		// answered removal back (whole, with its data: the rename into the
		// trash was not on the disk). Run after releasing s.mu so disk fsyncs
		// never stall unrelated engine requests.
		err = syncVolumeNames()
	}
	if err := errors.Join(err, discardVolumeData(data)); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

// syncVolumeNames makes the volumes' names durable: a created or removed
// volume's metadata file and directory, by syncing the two directories that
// name them (on the journaled OS disk the first sync's commit carries both).
func syncVolumeNames() error {
	return errors.Join(syncRecordDir(filepath.Join(volumeStore, "volume-meta")), syncRecordDir(filepath.Join(volumeStore, "volumes")))
}

// volumeTrash holds the data of removed volumes until it is deleted
// (removeVolumeLocked); beside volumes/, so a rename moves a tree there.
func volumeTrash() string { return filepath.Join(volumeStore, "volume-trash") }

// deleteVolumeData deletes a removed volume's data; a variable only so tests
// can see when it runs.
var deleteVolumeData = removeAllParallel

// removeAllParallel removes path and any children it contains, using bounded
// concurrency across subdirectories to speed up large workspace trees
// (node_modules, Go caches) while never following symlinks and falling back to
// os.RemoveAll on permission errors (such as 0555 module directories).
func removeAllParallel(path string) error {
	if path == "" {
		return nil
	}
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !info.IsDir() {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	sem := make(chan struct{}, dfConcurrency)
	var removeDir func(dir string) error
	removeDir = func(dir string) error {
		f, err := os.Open(dir)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			if errors.Is(err, os.ErrPermission) {
				return os.RemoveAll(dir)
			}
			return err
		}
		entries, readErr := f.ReadDir(-1)
		f.Close()
		var (
			subdirs  []string
			firstErr error
			permErr  bool
		)
		for _, e := range entries {
			child := filepath.Join(dir, e.Name())
			if e.Type() == fs.ModeDir {
				subdirs = append(subdirs, child)
				continue
			}
			if e.Type() == 0 {
				if st, serr := os.Lstat(child); serr == nil && st.IsDir() {
					subdirs = append(subdirs, child)
					continue
				}
			}
			if err := os.Remove(child); err != nil && !os.IsNotExist(err) {
				if errors.Is(err, os.ErrPermission) {
					permErr = true
				} else if firstErr == nil {
					firstErr = err
				}
			}
		}
		if len(subdirs) == 1 {
			if err := removeDir(subdirs[0]); err != nil && firstErr == nil {
				firstErr = err
			}
		} else if len(subdirs) > 1 {
			var (
				wg    sync.WaitGroup
				errMu sync.Mutex
			)
			record := func(err error) {
				if err == nil {
					return
				}
				errMu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				errMu.Unlock()
			}
			for _, sub := range subdirs[1:] {
				select {
				case sem <- struct{}{}:
					wg.Go(func() {
						defer func() { <-sem }()
						record(removeDir(sub))
					})
				default:
					record(removeDir(sub))
				}
			}
			record(removeDir(subdirs[0]))
			wg.Wait()
		}
		if permErr {
			return os.RemoveAll(dir)
		}
		if readErr != nil && firstErr == nil {
			firstErr = readErr
		}
		if err := os.Remove(dir); err != nil && !os.IsNotExist(err) {
			if errors.Is(err, os.ErrPermission) || errors.Is(err, unix.ENOTEMPTY) || errors.Is(err, unix.EEXIST) {
				return os.RemoveAll(dir)
			}
			if firstErr == nil {
				firstErr = err
			}
		}
		return firstErr
	}
	return removeDir(path)
}

// makeVolumeTrash makes volumeTrash (tests make it fail).
var makeVolumeTrash = func() error { return os.MkdirAll(volumeTrash(), 0700) }

// removeVolumeLocked removes the volume name. Under s.mu it only moves the
// volume's directory into volumeTrash and drops its metadata, so the name is
// free at once; the caller deletes the data it returns (discardVolumeData)
// once it has released s.mu. A volume's tree (a node_modules, a build cache)
// can take seconds to delete, and every engine request needs that lock. An
// engine start deletes what a crash left in volumeTrash (sweepVolumeTrash).
// Call with s.mu held.
func (s *dockerEngine) removeVolumeLocked(name string) (data string, err error) {
	if s.volumeInUse(name) {
		return "", fail(409, "volume is in use")
	}
	if err := makeVolumeTrash(); errors.Is(err, unix.ENOSPC) || errors.Is(err, unix.EDQUOT) {
		// The OS disk is full and the trash was never made (the engine makes
		// it at start; this one could not). A new directory needs a block
		// the disk does not have, so moving the data aside would leave every
		// removal failing, and the space a removal is for never coming back
		// (battle gate diskfull, run before-e31c400a-diskfull): delete it
		// here, under s.mu, however long that takes.
		log.Printf("volume %s: no room for the removed volumes' directory (%v): deleting its data in place", name, err)
		if err := deleteVolumeData(volumePath(name)); err != nil {
			return "", err
		}
		if err := os.Remove(volumeMeta(name)); err != nil && !os.IsNotExist(err) {
			return "", err
		}
		return "", nil
	} else if err != nil {
		return "", err
	}
	data = filepath.Join(volumeTrash(), name+"."+engineID()[:16])
	if err := os.Rename(volumePath(name), data); errors.Is(err, os.ErrNotExist) {
		data = ""
	} else if err != nil {
		return "", err
	}
	if err := os.Remove(volumeMeta(name)); err != nil && !os.IsNotExist(err) {
		return data, err
	}
	return data, nil
}

// discardVolumeData deletes data, what removeVolumeLocked moved aside ("" for
// nothing). Call without s.mu.
func discardVolumeData(data string) error {
	if data == "" {
		return nil
	}
	return deleteVolumeData(data)
}

// sweepVolumeTrash deletes, in the background, the data of volumes whose
// removal a stop or crash interrupted before it was deleted. Call before
// anything removes a volume.
func sweepVolumeTrash() {
	trash := volumeTrash()
	// Made now, while the disk has room: on a full OS disk the directory
	// could not be made, and a removal could then not move a volume aside.
	if err := makeVolumeTrash(); err != nil {
		log.Printf("make the removed volumes' directory: %v", err)
	}
	entries, err := os.ReadDir(trash)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("read removed volumes' data: %v", err)
		}
		return
	}
	go func() {
		for _, e := range entries {
			if err := os.RemoveAll(filepath.Join(trash, e.Name())); err != nil {
				log.Printf("delete a removed volume's data: %v", err)
			}
		}
	}()
}
