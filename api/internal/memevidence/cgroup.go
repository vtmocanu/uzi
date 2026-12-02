//go:build brokermemevidence

package memevidence

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// requiredStatKeys are the memory.stat keys the gate metric, the working set and the clean-file
// figure need, plus the two reclaim counters read at the end. A cgroup missing any of them cannot
// be measured, and the case is invalid.
var requiredStatKeys = []string{
	"anon", "file", "kernel", "sock", "shmem", "file_dirty", "file_writeback",
	"inactive_file", "active_file", "pgscan", "pgsteal",
}

// requiredEventKeys are the memory.events keys the OOM and reclaim verdicts rest on. A cgroup
// whose memory.events lacks one cannot tell "no OOM kill" from "an OOM kill I could not see", so
// the case is invalid.
var requiredEventKeys = []string{"high", "max", "oom", "oom_kill"}

// cgroupFiles are the open cgroup v2 files the observer samples. Each is read with a pread at
// offset 0, which cgroup files support, so the descriptors stay open for the whole case.
//
// buf is shared by every read, and a read's result is a slice of it that is valid only until the
// next read. mu therefore serialises whole readSample and readFinal calls, parsing included: the
// sampler goroutine and the final reads must never be inside one at the same time, or one parses
// the bytes the other just overwrote (an earlier version of the observer did exactly that and
// produced a record with an invalid case id and could have turned memory.peak into memory.current).
type cgroupFiles struct {
	dir     string
	stat    *os.File
	current *os.File
	events  *os.File
	peak    *os.File

	mu  sync.Mutex
	buf []byte
}

// cgroupDir finds this process's cgroup v2 directory. Inside a container with a private cgroup
// namespace it is /sys/fs/cgroup itself.
func cgroupDir() (string, error) {
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", fmt.Errorf("read /proc/self/cgroup: %w", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		rest, ok := strings.CutPrefix(line, "0::")
		if !ok {
			continue
		}
		rest = strings.TrimSpace(rest)
		if rest == "" || rest == "/" {
			return "/sys/fs/cgroup", nil
		}
		return filepath.Join("/sys/fs/cgroup", rest), nil
	}
	return "", errors.New("no cgroup v2 entry (0::) in /proc/self/cgroup")
}

func openCgroup() (*cgroupFiles, error) {
	dir, err := cgroupDir()
	if err != nil {
		return nil, err
	}
	c := &cgroupFiles{dir: dir, buf: make([]byte, 16<<10)}
	open := func(name string) (*os.File, error) {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			return nil, fmt.Errorf("open cgroup file %s: %w", name, err)
		}
		return f, nil
	}
	if c.stat, err = open("memory.stat"); err != nil {
		return nil, err
	}
	if c.current, err = open("memory.current"); err != nil {
		return nil, err
	}
	if c.events, err = open("memory.events"); err != nil {
		return nil, err
	}
	if c.peak, err = open("memory.peak"); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *cgroupFiles) close() {
	for _, f := range []*os.File{c.stat, c.current, c.events, c.peak} {
		if f != nil {
			_ = f.Close()
		}
	}
}

// readAt0 reads a whole cgroup file into the shared buffer. The result is valid until the next
// call, so callers parse it at once, and only with c.mu held.
func (c *cgroupFiles) readAt0(f *os.File) ([]byte, error) {
	for {
		n, err := f.ReadAt(c.buf, 0)
		if n < len(c.buf) {
			if err != nil && !errors.Is(err, io.EOF) {
				return nil, err
			}
			return c.buf[:n], nil
		}
		c.buf = make([]byte, 2*len(c.buf))
	}
}

// statLine splits one "key value" line; ok is false for a malformed line.
func statLine(line []byte) (key []byte, val uint64, ok bool) {
	sp := bytes.IndexByte(line, ' ')
	if sp <= 0 {
		return nil, 0, false
	}
	v, err := strconv.ParseUint(string(bytes.TrimSpace(line[sp+1:])), 10, 64)
	if err != nil {
		return nil, 0, false
	}
	return line[:sp], v, true
}

// eventCounts are the memory.events counters the samples carry.
type eventCounts struct {
	Low, High, Max, OOM, OOMKill, OOMGroupKill uint64
}

// sample is one reading of the cgroup.
type sample struct {
	Unix int64
	Mem  MemSnapshot
	Ev   eventCounts
}

// readSample reads memory.stat, memory.current and memory.events. A stat key that is absent is
// an error naming it: the case is invalid rather than measured on a partial metric.
func (c *cgroupFiles) readSample() (sample, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var s sample
	b, err := c.readAt0(c.stat)
	if err != nil {
		return s, fmt.Errorf("read memory.stat: %w", err)
	}
	var seen [11]bool
	for rest := b; len(rest) > 0; {
		line := rest
		if i := bytes.IndexByte(rest, '\n'); i >= 0 {
			line, rest = rest[:i], rest[i+1:]
		} else {
			rest = nil
		}
		k, v, ok := statLine(line)
		if !ok {
			continue
		}
		switch string(k) {
		case "anon":
			s.Mem.Anon, seen[0] = v, true
		case "file":
			s.Mem.File, seen[1] = v, true
		case "kernel":
			s.Mem.Kernel, seen[2] = v, true
		case "sock":
			s.Mem.Sock, seen[3] = v, true
		case "shmem":
			s.Mem.Shmem, seen[4] = v, true
		case "file_dirty":
			s.Mem.FileDirty, seen[5] = v, true
		case "file_writeback":
			s.Mem.FileWriteback, seen[6] = v, true
		case "inactive_file":
			s.Mem.InactiveFile, seen[7] = v, true
		case "active_file":
			s.Mem.ActiveFile, seen[8] = v, true
		case "pgscan":
			seen[9] = true
		case "pgsteal":
			seen[10] = true
		}
	}
	for i, ok := range seen {
		if !ok {
			return s, fmt.Errorf("memory.stat has no %q key", requiredStatKeys[i])
		}
	}
	b, err = c.readAt0(c.current)
	if err != nil {
		return s, fmt.Errorf("read memory.current: %w", err)
	}
	cur, err := strconv.ParseUint(string(bytes.TrimSpace(b)), 10, 64)
	if err != nil {
		return s, fmt.Errorf("parse memory.current: %w", err)
	}
	s.Mem.Current = cur
	s.Mem.finish()
	b, err = c.readAt0(c.events)
	if err != nil {
		return s, fmt.Errorf("read memory.events: %w", err)
	}
	var seenEv [4]bool // high, max, oom, oom_kill: requiredEventKeys
	for rest := b; len(rest) > 0; {
		line := rest
		if i := bytes.IndexByte(rest, '\n'); i >= 0 {
			line, rest = rest[:i], rest[i+1:]
		} else {
			rest = nil
		}
		k, v, ok := statLine(line)
		if !ok {
			continue
		}
		switch string(k) {
		case "low":
			s.Ev.Low = v
		case "high":
			s.Ev.High, seenEv[0] = v, true
		case "max":
			s.Ev.Max, seenEv[1] = v, true
		case "oom":
			s.Ev.OOM, seenEv[2] = v, true
		case "oom_kill":
			s.Ev.OOMKill, seenEv[3] = v, true
		case "oom_group_kill":
			s.Ev.OOMGroupKill = v
		}
	}
	for i, ok := range seenEv {
		if !ok {
			return s, fmt.Errorf("memory.events has no %q key", requiredEventKeys[i])
		}
	}
	s.Unix = time.Now().UnixNano()
	return s, nil
}

// finish derives the three composite figures from the raw counters.
func (m *MemSnapshot) finish() {
	m.Gate = m.Anon + m.Shmem + m.Kernel + m.Sock + m.FileDirty + m.FileWriteback
	if m.Current > m.InactiveFile {
		m.WorkingSet = m.Current - m.InactiveFile
	} else {
		m.WorkingSet = 0
	}
	if m.File > m.FileDirty+m.FileWriteback {
		m.CleanFile = m.File - m.FileDirty - m.FileWriteback
	} else {
		m.CleanFile = 0
	}
}

// readFinal reads memory.peak, the full memory.events and the full memory.stat. The observer
// calls it after the child has exited and the sampler has stopped, and before it exits itself, so
// the cgroup is alive (PID 1 is in it). A memory.events without one of requiredEventKeys is an
// error.
func (c *cgroupFiles) readFinal() (KernelFinal, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var k KernelFinal
	b, err := c.readAt0(c.peak)
	if err != nil {
		return k, fmt.Errorf("read memory.peak: %w", err)
	}
	k.MemoryPeak, err = strconv.ParseUint(string(bytes.TrimSpace(b)), 10, 64)
	if err != nil {
		return k, fmt.Errorf("parse memory.peak: %w", err)
	}
	if mb, err := os.ReadFile(filepath.Join(c.dir, "memory.max")); err == nil {
		k.MemoryMax = strings.TrimSpace(string(mb))
	}
	k.Events = map[string]uint64{}
	b, err = c.readAt0(c.events)
	if err != nil {
		return k, fmt.Errorf("read memory.events: %w", err)
	}
	for _, line := range bytes.Split(b, []byte{'\n'}) {
		if key, v, ok := statLine(line); ok {
			k.Events[string(key)] = v
		}
	}
	for _, key := range requiredEventKeys {
		if _, ok := k.Events[key]; !ok {
			return k, fmt.Errorf("final memory.events has no %q key", key)
		}
	}
	k.Stat = map[string]uint64{}
	b, err = c.readAt0(c.stat)
	if err != nil {
		return k, fmt.Errorf("read memory.stat: %w", err)
	}
	for _, line := range bytes.Split(b, []byte{'\n'}) {
		if key, v, ok := statLine(line); ok {
			k.Stat[string(key)] = v
		}
	}
	for _, key := range requiredStatKeys {
		if _, ok := k.Stat[key]; !ok {
			return k, fmt.Errorf("final memory.stat has no %q key", key)
		}
	}
	k.Pgscan, k.Pgsteal = k.Stat["pgscan"], k.Stat["pgsteal"]
	return k, nil
}

// allocatedBytes sums st_blocks*512 over every entry under dir (directories included). Entries
// that vanish while the walk runs are skipped: the scratch is being written and removed.
func allocatedBytes(dir string) (int64, error) {
	var total int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil // a vanished entry is not an error of the walk
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			total += int64(st.Blocks) * 512
		}
		return nil
	})
	return total, err
}
