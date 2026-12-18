package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// The engine's records (containers, networks, volumes) live on the guest's OS
// disk, a journaled ext4 filesystem. There every fsync of a directory is a
// full journal commit (ext4_fsync_journal: ext4_force_commit), and one commit
// makes durable everything the filesystem completed before it: the journal is
// one sequence of transactions, and a commit writes its record behind a
// pre-flush. A commit costs the host disk two ordered flushes (the device has
// no FUA), and the record pattern "fsync the file, rename it, fsync the
// directory" paid for two of them per save.
//
// writeOut is the first half of that fsync without its commit: it writes f's
// dirty pages and waits for them (sync_file_range WAIT_BEFORE|WRITE|
// WAIT_AFTER, what fsync's file_write_and_wait_range does). When it returns,
// the blocks are allocated and the file's size updated in the journal's
// running or an earlier transaction, an unwritten extent is converted (ext4
// ends a page's writeback only after that conversion), and the data is on the
// device. So no commit that carries a later rename of f can carry a torn or
// empty f, and the next commit's pre-flush puts the data on stable storage:
// a following directory sync makes a renamed record durable with the one
// commit, and without it the rename alone is still atomic across a crash.
//
// Anywhere else (tmpfs or overlayfs in tests, an ext4 without a journal) it is
// fsync, which leaves that pattern as it was.
var writeOut = func(f *os.File) error {
	if !onJournaledExt4(f) {
		return f.Sync()
	}
	for {
		err := unix.SyncFileRange(int(f.Fd()), 0, 0, unix.SYNC_FILE_RANGE_WAIT_BEFORE|unix.SYNC_FILE_RANGE_WRITE|unix.SYNC_FILE_RANGE_WAIT_AFTER)
		if err != unix.EINTR {
			return err
		}
	}
}

// writeFileOut is os.WriteFile followed by writeOut.
func writeFileOut(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = writeOut(f)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

type fileOutSpec struct {
	path  string
	data  []byte
	mode  os.FileMode
	chmod bool
}

var defaultWriteOutPtr = reflect.ValueOf(writeOut).Pointer()

func usingDefaultWriteOut() bool {
	return writeOut != nil && reflect.ValueOf(writeOut).Pointer() == defaultWriteOutPtr
}

// writeFilesOut writes every file in specs and ensures all data reaches the
// device before returning. On journaled ext4 (when writeOut is not hooked by
// tests), it overlaps SYNC_FILE_RANGE_WRITE across all files before waiting
// so a multi-file record commit (e.g. resolv.conf + network.tmp) pays one
// writeback wait instead of N serial ones.
func writeFilesOut(specs ...fileOutSpec) error {
	if len(specs) == 0 {
		return nil
	}
	if len(specs) == 1 || !usingDefaultWriteOut() {
		for _, sp := range specs {
			if err := writeFileOut(sp.path, sp.data, sp.mode); err != nil {
				return err
			}
			if sp.chmod {
				if err := os.Chmod(sp.path, sp.mode); err != nil {
					return err
				}
			}
		}
		return nil
	}
	files := make([]*os.File, 0, len(specs))
	ext4 := make([]bool, 0, len(specs))
	closeAll := func() {
		for _, f := range files {
			if f != nil {
				_ = f.Close()
			}
		}
	}
	for _, sp := range specs {
		f, err := os.OpenFile(sp.path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, sp.mode)
		if err != nil {
			closeAll()
			return err
		}
		if _, err := f.Write(sp.data); err != nil {
			_ = f.Close()
			closeAll()
			return err
		}
		if sp.chmod {
			if err := f.Chmod(sp.mode); err != nil {
				_ = f.Close()
				closeAll()
				return err
			}
		}
		files = append(files, f)
		ext4 = append(ext4, onJournaledExt4(f))
	}
	// Kick off asynchronous page writeback for every ext4 file first so the
	// block layer merges/pipelines their extents concurrently.
	for i, f := range files {
		if ext4[i] {
			_ = unix.SyncFileRange(int(f.Fd()), 0, 0, unix.SYNC_FILE_RANGE_WRITE)
		}
	}
	var err error
	for i, f := range files {
		if err == nil {
			if ext4[i] {
				for {
					err = unix.SyncFileRange(int(f.Fd()), 0, 0, unix.SYNC_FILE_RANGE_WAIT_BEFORE|unix.SYNC_FILE_RANGE_WRITE|unix.SYNC_FILE_RANGE_WAIT_AFTER)
					if err != unix.EINTR {
						break
					}
				}
			} else {
				err = f.Sync()
			}
		}
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	return err
}

func journaledExt4Device(f *os.File) (uint64, bool) {
	var fs unix.Statfs_t
	if unix.Fstatfs(int(f.Fd()), &fs) != nil || fs.Type != unix.EXT4_SUPER_MAGIC {
		return 0, false
	}
	var st unix.Stat_t
	if unix.Fstat(int(f.Fd()), &st) != nil {
		return 0, false
	}
	if !journaled(st.Dev) {
		return 0, false
	}
	return st.Dev, true
}

func pathJournaledExt4Device(path string) (uint64, bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	return journaledExt4Device(f)
}

func onJournaledExt4(f *os.File) bool {
	_, ok := journaledExt4Device(f)
	return ok
}

// recordCommits and recordWrites count the container records' durable saves
// and the ones that need only be whole (dockerRecord.writeIn), for the
// engine's metrics. journalCommitsCoalesced counts callers that shared a
// journaled ext4 directory commit via deviceJournalSyncer instead of paying
// for an extra ordered disk flush of their own.
var recordCommits, recordWrites, journalCommitsCoalesced atomic.Int64

type journalCommitWaiter struct {
	done    chan struct{}
	runDone chan struct{}
	err     error
}

type journalDevice struct {
	mu        sync.Mutex
	running   bool
	curDone   chan struct{}
	nextBatch *journalCommitWaiter
}

// deviceJournalSyncer coalesces concurrent ext4 directory fsyncs on the same
// journaled block device into one jbd2 commit per wave while preserving strict
// linearizability: every caller waits for a commit that BEGAN strictly after
// it entered sync, and receives that commit's exact error.
type deviceJournalSyncer struct {
	devices sync.Map // uint64 (st.Dev) -> *journalDevice
}

var journalSync deviceJournalSyncer

func (j *deviceJournalSyncer) device(dev uint64) *journalDevice {
	if v, ok := j.devices.Load(dev); ok {
		return v.(*journalDevice)
	}
	d := &journalDevice{}
	actual, _ := j.devices.LoadOrStore(dev, d)
	return actual.(*journalDevice)
}

func (j *deviceJournalSyncer) finish(st *journalDevice, myDone chan struct{}) {
	st.mu.Lock()
	if next := st.nextBatch; next != nil {
		next.runDone = make(chan struct{})
		st.curDone = next.runDone
		st.nextBatch = nil
		close(myDone)
	} else {
		st.running = false
		st.curDone = nil
		close(myDone)
	}
	st.mu.Unlock()
}

func (j *deviceJournalSyncer) sync(dev uint64, commit func() error) error {
	st := j.device(dev)
	st.mu.Lock()
	if !st.running {
		st.running = true
		myDone := make(chan struct{})
		st.curDone = myDone
		st.mu.Unlock()
		defer j.finish(st, myDone)
		return commit()
	}
	if st.nextBatch != nil {
		batch := st.nextBatch
		st.mu.Unlock()
		journalCommitsCoalesced.Add(1)
		<-batch.done
		return batch.err
	}
	batch := &journalCommitWaiter{done: make(chan struct{})}
	st.nextBatch = batch
	waitFor := st.curDone
	st.mu.Unlock()

	<-waitFor
	myDone := batch.runDone
	defer j.finish(st, myDone)
	var err error
	panicking := true
	defer func() {
		if panicking {
			batch.err = errors.New("journal commit panicked")
		} else {
			batch.err = err
		}
		close(batch.done)
	}()
	err = commit()
	panicking = false
	return err
}

func syncDir(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer d.Close()
	if dev, ok := journaledExt4Device(d); ok {
		return journalSync.sync(dev, d.Sync)
	}
	return d.Sync()
}

func usingDefaultSync(fn, defaultFn func(string) error) bool {
	return fn != nil && defaultFn != nil && reflect.ValueOf(fn).Pointer() == reflect.ValueOf(defaultFn).Pointer()
}

func usingDefaultWriteRecord() bool {
	return writeRecord != nil && reflect.ValueOf(writeRecord).Pointer() == reflect.ValueOf(dockerRecord.writeIn).Pointer()
}

// syncDirs commits every directory in paths, paying at most one ext4 journal
// commit per journaled ext4 device (since one jbd2 commit makes durable every
// rename/mkdir completed on that filesystem before the commit began).
func syncDirs(paths ...string) error {
	return syncHookedDirs(syncDir, syncDir, paths...)
}

// syncHookedDirs is syncDirs that calls fn for every path whenever a test has
// replaced fn (i.e. fn != defaultFn), preserving per-directory test hooks.
func syncHookedDirs(fn, defaultFn func(string) error, paths ...string) error {
	if len(paths) == 0 {
		return nil
	}
	if !usingDefaultSync(fn, defaultFn) {
		var errs []error
		for _, p := range paths {
			errs = append(errs, fn(p))
		}
		return errors.Join(errs...)
	}
	var (
		seenDevs []uint64
		errs     []error
	)
	for _, p := range paths {
		d, err := os.Open(p)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if dev, ok := journaledExt4Device(d); ok {
			already := false
			for _, seen := range seenDevs {
				if seen == dev {
					already = true
					break
				}
			}
			if already {
				d.Close()
				continue
			}
			err = journalSync.sync(dev, d.Sync)
			d.Close()
			if err != nil {
				errs = append(errs, err)
			} else {
				seenDevs = append(seenDevs, dev)
			}
			continue
		}
		err = d.Sync()
		d.Close()
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// syncedByEarlierCommit reports whether an ext4 journal commit already
// completed on anchor's device (after path was mutated) covers path too.
func syncedByEarlierCommit(anchor, path string) bool {
	if !usingDefaultSync(syncRecordDir, syncDir) || !usingDefaultWriteRecord() {
		return false
	}
	devA, okA := pathJournaledExt4Device(anchor)
	if !okA {
		return false
	}
	devB, okB := pathJournaledExt4Device(path)
	return okB && devA == devB
}

var containerdMetaDir = "/var/lib/containerd/io.containerd.metadata.v1.bolt"

// sameJournaledExt4Device reports whether pathA and pathB reside on the same
// full-journal ext4 block device (fast_commit disabled), so a subsequent
// fdatasync/commit on pathB's device is guaranteed to commit metadata updates
// previously renamed on pathA.
func sameJournaledExt4Device(pathA, pathB string) bool {
	devA, okA := pathJournaledExt4Device(pathA)
	if !okA {
		return false
	}
	devB, okB := pathJournaledExt4Device(pathB)
	return okB && devA == devB
}

var journaledDevices sync.Map // device number -> bool

const (
	ext4SuperMagic       = 0xEF53
	ext4SuperblockOffset = 1024
	ext4CompatFastCommit = 0x0400
)

func ext4SuperblockHasFastCommit(sb []byte) bool {
	if len(sb) < 0x60 {
		return false
	}
	if binary.LittleEndian.Uint16(sb[0x38:]) != ext4SuperMagic {
		return false
	}
	return binary.LittleEndian.Uint32(sb[0x5C:])&ext4CompatFastCommit != 0
}

func deviceHasExt4FastCommit(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	sb := make([]byte, 1024)
	if _, err := f.ReadAt(sb, ext4SuperblockOffset); err != nil {
		return false
	}
	return ext4SuperblockHasFastCommit(sb)
}

// ext4FastCommitActive reports whether Linux ext4 fast_commit (compat bit
// 0x0400) is enabled on block device name (e.g. "vda") by reading its on-disk
// superblock directly. (/proc/fs/ext4/<dev>/fc_info prints "fc stats:" even
// when fast_commit is disabled.) Under fast_commit, fsync(dirA) may fast-commit
// only dirA rather than forcing a full jbd2 transaction commit, so
// multi-directory coalescing and cross-file commit piggybacking must not assume
// a single full journal commit.
func ext4FastCommitActive(devName string) bool {
	return deviceHasExt4FastCommit("/dev/" + devName)
}

// journaled reports whether the ext4 filesystem on dev has a loaded internal
// journal without fast_commit: jbd2 names it <block device>-8 under
// /proc/fs/jbd2 (inode 8).
func journaled(dev uint64) bool {
	if v, ok := journaledDevices.Load(dev); ok {
		return v.(bool)
	}
	ok := false
	if b, err := os.ReadFile(fmt.Sprintf("/sys/dev/block/%d:%d/uevent", unix.Major(dev), unix.Minor(dev))); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if name, found := strings.CutPrefix(line, "DEVNAME="); found && name != "" && !strings.Contains(name, "/") {
				if _, err := os.Stat("/proc/fs/jbd2/" + name + "-8"); err == nil && !ext4FastCommitActive(name) {
					ok = true
				}
			}
		}
	}
	journaledDevices.Store(dev, ok)
	return ok
}
