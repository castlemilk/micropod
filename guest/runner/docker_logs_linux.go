package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const dockerDefaultLogDriver = "json-file"
const dockerOutputName = "output"
const dockerRuntimeLogName = "runtime.log"

// dockerDefaultLogMaxBytes bounds unbounded container logs so a runaway
// process cannot fill disk.ext4 when the caller did not specify --log-opt max-size.
const dockerDefaultLogMaxBytes int64 = 256 << 20

// parseDockerLogSize parses Docker's json-file max-size syntax (e.g. "10m",
// "512k", "1g", or raw byte count) and returns bytes.
func parseDockerLogSize(raw string) (int64, error) {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return 0, fmt.Errorf("empty max-size")
	}
	if s == "-1" {
		return 0, nil // unlimited
	}
	var mult int64 = 1
	switch {
	case strings.HasSuffix(s, "k"):
		mult = 1 << 10
		s = s[:len(s)-1]
	case strings.HasSuffix(s, "m"):
		mult = 1 << 20
		s = s[:len(s)-1]
	case strings.HasSuffix(s, "g"):
		mult = 1 << 30
		s = s[:len(s)-1]
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid max-size %q", raw)
	}
	if n > (1<<62)/mult {
		return 0, fmt.Errorf("max-size %q overflows", raw)
	}
	return n * mult, nil
}

func (c dockerLogConfig) maxLogBytes() int64 {
	if raw, ok := c.Config["max-size"]; ok && strings.TrimSpace(raw) != "" {
		if n, err := parseDockerLogSize(raw); err == nil {
			return n
		}
	}
	return dockerDefaultLogMaxBytes
}

type dockerLogConfig struct {
	Type   string
	Config map[string]string
}

func (c dockerLogConfig) withDefault() dockerLogConfig {
	if c.Type == "" {
		c.Type = dockerDefaultLogDriver
	}
	if c.Config == nil {
		c.Config = map[string]string{}
	}
	return c
}

func (c dockerLogConfig) validate() error {
	if c.Type == "none" {
		if len(c.Config) > 0 {
			return errors.New("log driver \"none\" does not accept log options")
		}
		return nil
	}
	if c.Type != dockerDefaultLogDriver {
		return fmt.Errorf("Docker log driver %q is unsupported. Use json-file or none", c.Type)
	}
	for key, val := range c.Config {
		switch key {
		case "max-size":
			if _, err := parseDockerLogSize(val); err != nil {
				return fmt.Errorf("json-file log option %q: %w", key, err)
			}
		case "max-file":
			n, err := strconv.Atoi(strings.TrimSpace(val))
			if err != nil || n <= 0 {
				return fmt.Errorf("json-file log option %q: expected positive integer, got %q", key, val)
			}
		default:
			return fmt.Errorf("json-file log option %q is unsupported (supported: max-size, max-file)", key)
		}
	}
	return nil
}

func (c *dockerContainer) logPath() string { return filepath.Join(c.dir(), dockerOutputName) }

func removeDockerRuntimeLog(directory string) error {
	err := os.Remove(filepath.Join(directory, dockerRuntimeLogName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

type dockerLogWatermark struct {
	end                           int64
	historyError, generationError string
}

func (c *dockerContainer) logWatermark() dockerLogWatermark {
	return dockerLogWatermark{c.outputBytes, c.LogError, c.generationLogError}
}

// dockerLogClock is when a frame is written; a variable only so tests can
// set the times.
var dockerLogClock = time.Now

// appendDockerOutput owns one generation's writer. It publishes offsets only
// after complete frames are readable by independent attached clients.
func (s *dockerEngine) appendDockerOutput(c *dockerContainer, f dockerOutputFile, offset int64) (outputSink, func() (int64, bool)) {
	frame := make([]byte, 8, 8+(32<<10))
	initialOffset := offset
	maxBytes := c.Config.HostConfig.LogConfig.maxLogBytes()
	dropped := false
	capped := false
	var mu sync.Mutex
	// The log's file has its times beside it (docker_log_times_linux.go); a
	// writer that is not a file (a test's) keeps none.
	var times *dockerLogTimesWriter
	if file, ok := f.(*os.File); ok {
		times = &dockerLogTimesWriter{path: file.Name() + dockerLogTimesSuffix, from: offset}
	}
	recordError := func(err error) {
		log.Printf("Docker container %s log: %v", c.ID, err)
		s.mu.Lock()
		defer s.mu.Unlock()
		if c.generationLogError == "" {
			c.generationLogError = err.Error()
		}
		if c.LogError == "" {
			c.LogError = err.Error()
		}
		c.signal()
	}
	// The writer serializes stdout and stderr. Readers only refer to the
	// published offsets, and the caller seals after both copies have returned.
	write := func(stream string, data []byte) error {
		mu.Lock()
		defer mu.Unlock()
		if dropped || capped || len(data) == 0 {
			return nil
		}
		if maxBytes > 0 && offset+8+int64(len(data)) > maxBytes {
			capped = true
			log.Printf("Docker container %s log reached max-size (%d bytes); dropping further output", c.ID, maxBytes)
			return nil
		}
		frame[0] = 1
		if stream == "stderr" {
			frame[0] = 2
		}
		binary.BigEndian.PutUint32(frame[4:], uint32(len(data)))
		record := append(frame[:8], data...)
		written := dockerLogClock()
		if n, err := f.Write(record); err != nil || n != len(record) {
			if err == nil {
				err = io.ErrShortWrite
			}
			dropped = true
			if n != 0 {
				err = errors.Join(err, f.Truncate(offset))
			}
			recordError(err)
			// Keep reading the process's pipes after a logging failure. The
			// runtime's real exit stays available through wait and inspect.
			return nil
		}
		// Before the offset is published: a reader never sees a frame
		// without the time it was written.
		times.note(offset, written)
		offset += int64(len(record))
		s.mu.Lock()
		c.outputBytes = offset
		c.signal()
		s.mu.Unlock()
		return nil
	}
	seal := func() (int64, bool) {
		mu.Lock()
		times.close()
		mu.Unlock()
		if c.Config.HostConfig.LogConfig.Type == "none" {
			_ = f.Truncate(0)
			return 0, false
		}
		if c.Config.HostConfig.AutoRemove || offset == initialOffset {
			return 0, false
		}
		// The record that holds this offset is saved durably next (the exit's
		// save). Written out first, the log is durable with that save's one
		// journal commit, never after the offset that covers it (writeOut).
		if err := writeOutput(f); err != nil {
			recordError(err)
			return 0, false
		}
		return offset, true
	}
	return write, seal
}

// writeOutput is writeOut for the log file, Sync for any other writer.
func writeOutput(f dockerOutputFile) error {
	if file, ok := f.(*os.File); ok {
		return writeOut(file)
	}
	return f.Sync()
}

type dockerOutputFile interface {
	io.Writer
	Truncate(int64) error
	Sync() error
}

// A completed retained generation writes its log out before the durable save
// of its offset (writeOutput), so the offset never covers bytes a crash lost.
// Older catalogs have offset zero. Scan only the suffix after a valid offset,
// using bounded storage, then trim a frame interrupted by a worker crash.
func (c *dockerContainer) recoverDockerOutput(directory string) error {
	f, err := os.OpenFile(filepath.Join(directory, dockerOutputName), os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	end := info.Size()
	base := c.LogOffset
	validOffset := base >= 0 && base <= end
	if !validOffset {
		base = 0
		c.LogOffset = 0
		c.LogError = "log is shorter than its last saved offset"
	}
	if base == end && validOffset {
		c.outputBytes = end
		return nil
	}
	start := base
	r := bufio.NewReaderSize(io.NewSectionReader(f, base, end-base), 32<<10)
	for end-base >= 8 {
		var header [8]byte
		if _, err := io.ReadFull(r, header[:]); err != nil {
			return err
		}
		size := int64(binary.BigEndian.Uint32(header[4:]))
		if (header[0] != 1 && header[0] != 2) || !slices.Equal(header[1:4], []byte{0, 0, 0}) || size > end-base-8 {
			break
		}
		if _, err := io.CopyN(io.Discard, r, size); err != nil {
			return err
		}
		base += 8 + size
	}
	if base != end {
		if err := f.Truncate(base); err != nil {
			return err
		}
		// The times of frames the log no longer has would name offsets
		// inside the next generation's frames.
		if err := trimDockerLogTimesIn(directory, base); err != nil {
			log.Printf("trim the log times of %s: %v", directory, err)
		}
		if c.LogError == "" {
			c.LogError = "discarded an incomplete log frame during recovery"
		}
	}
	c.outputBytes = base
	if !validOffset || base != start || base != end {
		if err := f.Sync(); err != nil {
			return err
		}
		c.LogOffset = base
		return c.dockerRecord.saveIn(directory)
	}
	return nil
}
