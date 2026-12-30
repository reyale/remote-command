package daemon

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

// These figures come straight from the kernel, from the places that Prometheus's
// node_exporter and cAdvisor read too: /proc/stat, meminfo, loadavg and pressure
// for the host, and the containers' cgroups for the agents.

const (
	sampleEvery = 5 * time.Second

	// The share of the last minute in which some work had to wait.
	memoryStall = 10
	cpuStall    = 50
)

type usage struct {
	cpus     float64 // cores in use
	memoryMB int64   // without the file cache that can be dropped, as docker stats counts it
}

type boxID struct {
	id  string
	pid int
}

type reading struct {
	at  time.Time
	cpu time.Duration
	id  string
}

type sampler struct {
	proc, cgroup, disk string // folders, which tests replace

	mu     sync.Mutex
	boxes  map[string]boxID // running containers by agent, as last listed
	host   *api.Metrics
	agents map[string]usage

	// Only for the sampling itself.
	busy, total uint64
	last        map[string]reading
}

func newSampler(home string) *sampler {
	return &sampler{proc: "/proc", cgroup: "/sys/fs/cgroup", disk: home, boxes: map[string]boxID{}, agents: map[string]usage{}, last: map[string]reading{}}
}

func (s *sampler) run(ctx context.Context) {
	tick := time.NewTicker(sampleEvery)
	defer tick.Stop()
	s.sample(time.Now())
	first := time.After(time.Second) // CPU use needs two readings
	for {
		select {
		case <-ctx.Done():
			return
		case <-first:
		case <-tick.C:
		}
		s.sample(time.Now())
	}
}

func (s *sampler) seen(cs map[string]container) {
	boxes := map[string]boxID{}
	for name, c := range cs {
		if c.State.Pid > 0 && c.up() {
			boxes[name] = boxID{c.ID, c.State.Pid}
		}
	}
	s.mu.Lock()
	s.boxes = boxes
	s.mu.Unlock()
}

func (s *sampler) metrics() *api.Metrics {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.host
}

func (s *sampler) agent(name string) usage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.agents[name]
}

func (s *sampler) sample(now time.Time) {
	s.mu.Lock()
	boxes := s.boxes
	s.mu.Unlock()
	agents, last := map[string]usage{}, map[string]reading{}
	for name, b := range boxes {
		cpu, mem, ok := s.box(b)
		if !ok {
			continue
		}
		u := usage{memoryMB: mem >> 20}
		if p := s.last[name]; p.id == b.id && now.After(p.at) && cpu >= p.cpu {
			u.cpus = (cpu - p.cpu).Seconds() / now.Sub(p.at).Seconds()
		}
		agents[name], last[name] = u, reading{now, cpu, b.id}
	}
	s.last = last
	h := s.readHost()
	s.mu.Lock()
	s.agents = agents
	if h != nil {
		s.host = h
	}
	s.mu.Unlock()
}

func read(parts ...string) string {
	b, _ := os.ReadFile(filepath.Join(parts...))
	return string(b)
}

// field returns the number after a name, in files with one "name value" a line.
func field(text, name string) (int64, bool) {
	for l := range strings.Lines(text) {
		if f := strings.Fields(l); len(f) >= 2 && f[0] == name {
			n, err := strconv.ParseInt(f[1], 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}

func number(text string) (int64, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
	return n, err == nil
}

// box reads a container's cgroup, version 1 or 2. The process tells which one it is in.
func (s *sampler) box(b boxID) (cpu time.Duration, mem int64, ok bool) {
	paths := map[string]string{}
	for l := range strings.Lines(read(s.proc, strconv.Itoa(b.pid), "cgroup")) {
		f := strings.SplitN(strings.TrimSpace(l), ":", 3)
		// Without the container's ID in it, this is some other, later process.
		if len(f) == 3 && b.id != "" && strings.Contains(f[2], b.id) {
			for c := range strings.SplitSeq(f[1], ",") {
				paths[c] = f[2]
			}
		}
	}
	if p, v1 := paths["memory"]; v1 {
		used, ok1 := number(read(s.cgroup, "memory", p, "memory.usage_in_bytes"))
		cache, _ := field(read(s.cgroup, "memory", p, "memory.stat"), "total_inactive_file")
		ns, ok2 := number(read(s.cgroup, "cpuacct", paths["cpuacct"], "cpuacct.usage"))
		return time.Duration(ns), max(0, used-cache), ok1 && ok2
	}
	p, v2 := paths[""]
	if !v2 {
		return 0, 0, false
	}
	used, ok1 := number(read(s.cgroup, p, "memory.current"))
	cache, _ := field(read(s.cgroup, p, "memory.stat"), "inactive_file")
	us, ok2 := field(read(s.cgroup, p, "cpu.stat"), "usage_usec")
	return time.Duration(us) * time.Microsecond, max(0, used-cache), ok1 && ok2
}

func (s *sampler) readHost() *api.Metrics {
	m := &api.Metrics{}
	info := read(s.proc, "meminfo")
	total, ok1 := field(info, "MemTotal:")
	free, ok2 := field(info, "MemAvailable:")
	if !ok1 || !ok2 || total <= 0 {
		return nil
	}
	m.MemoryMB, m.MemoryUsedMB = total>>10, (total-free)>>10
	stat, _, _ := strings.Cut(read(s.proc, "stat"), "\n")
	var busy, all uint64
	for i, f := range strings.Fields(stat) {
		if n, err := strconv.ParseUint(f, 10, 64); err == nil && i <= 8 { // guest time is already in user time
			all += n
			if i != 4 && i != 5 { // idle, and idle while waiting for a disk
				busy += n
			}
		}
	}
	if all > s.total && busy >= s.busy && s.total > 0 {
		m.CPUPercent = 100 * float64(busy-s.busy) / float64(all-s.total)
	}
	s.busy, s.total = busy, all
	if f := strings.Fields(read(s.proc, "loadavg")); len(f) > 0 {
		m.Load, _ = strconv.ParseFloat(f[0], 64)
	}
	var st syscall.Statfs_t
	if syscall.Statfs(s.disk, &st) == nil && st.Blocks > 0 {
		// As df counts it, without the part that only root may use.
		m.DiskPercent = 100 * float64(st.Blocks-st.Bfree) / float64(st.Blocks-st.Bfree+st.Bavail)
		if st.Bavail*20 < st.Blocks {
			m.Conditions = append(m.Conditions, api.DiskPressure)
		}
	}
	if free*20 < total || s.stalled("memory") >= memoryStall {
		m.Conditions = append(m.Conditions, api.MemoryPressure)
	}
	if s.stalled("cpu") >= cpuStall {
		m.Conditions = append(m.Conditions, api.CPUPressure)
	}
	return m
}

// stalled is the percentage of the last minute in which some task waited for
// this resource. Kernels without these figures count as fine.
func (s *sampler) stalled(what string) float64 {
	for f := range strings.FieldsSeq(read(s.proc, "pressure", what)) {
		if v, ok := strings.CutPrefix(f, "avg60="); ok { // the first line is "some"
			n, _ := strconv.ParseFloat(v, 64)
			return n
		}
	}
	return 0
}

// ---- In broadcasts

var conditions = []string{api.DiskPressure, api.MemoryPressure, api.CPUPressure}

func clamp(v, top float64) float64 { return math.Round(max(0, min(v, top))) }

// gauges is what an announcement says about a host, 16 bytes in all:
//
//	0 CPU % | 1 disk % | 2 conditions, a bit each | 3 reserved | 4 load x 100 (2)
//	6 reserved (2) | 8 memory used, MB (4) | 12 memory, MB (4)
//
// Anyone can send an announcement, so these figures are only for display.
type gauges struct {
	CPU, Disk, Conditions byte
	Load                  uint16
	UsedMB, MemoryMB      uint32 // MemoryMB is 0 if there are no figures
}

const gaugesSize = 16

func toGauges(m *api.Metrics) gauges {
	if m == nil {
		return gauges{}
	}
	g := gauges{CPU: byte(clamp(m.CPUPercent, 100)), Disk: byte(clamp(m.DiskPercent, 100)), Load: uint16(clamp(m.Load*100, 65535)),
		UsedMB: uint32(clamp(float64(m.MemoryUsedMB), 1<<31)), MemoryMB: uint32(clamp(float64(m.MemoryMB), 1<<31))}
	for i, c := range conditions {
		if slices.Contains(m.Conditions, c) {
			g.Conditions |= 1 << i
		}
	}
	return g
}

func (g gauges) metrics() *api.Metrics {
	if g.MemoryMB == 0 {
		return nil
	}
	m := &api.Metrics{CPUPercent: float64(min(g.CPU, 100)), DiskPercent: float64(min(g.Disk, 100)), Load: float64(g.Load) / 100,
		MemoryUsedMB: int64(min(g.UsedMB, g.MemoryMB)), MemoryMB: int64(g.MemoryMB)}
	for i, c := range conditions {
		if g.Conditions&(1<<i) != 0 {
			m.Conditions = append(m.Conditions, c)
		}
	}
	return m
}
