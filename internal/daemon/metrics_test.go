package daemon

import (
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

func fakeKernel(t *testing.T) (*sampler, func(path, text string)) {
	dir := t.TempDir()
	s := newSampler(dir)
	s.proc, s.cgroup = filepath.Join(dir, "proc"), filepath.Join(dir, "cg")
	write := func(path, text string) {
		t.Helper()
		p := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return s, write
}

func TestHostMetrics(t *testing.T) {
	s, write := fakeKernel(t)
	if s.readHost() != nil {
		t.Error("figures from nothing")
	}
	write("proc/meminfo", "MemTotal:  1048576 kB\nMemFree: 1 kB\nMemAvailable:   262144 kB\n")
	write("proc/loadavg", "1.50 0.1 0.1 1/2 3\n")
	write("proc/stat", "cpu  100 0 100 700 100 0 0 0 50 0\ncpu0 1 1 1 1\n")
	s.readHost()
	write("proc/stat", "cpu  130 0 110 740 120 0 0 0 90 0\ncpu0 1 1 1 1\n") // 40 of 100 ticks busy
	m := s.readHost()
	if m.CPUPercent != 40 || m.Load != 1.5 || m.MemoryMB != 1024 || m.MemoryUsedMB != 768 || m.DiskPercent <= 0 {
		t.Errorf("%+v", m)
	}
	has := func(c string) bool {
		for _, x := range s.readHost().Conditions {
			if x == c {
				return true
			}
		}
		return false
	}
	if has(api.MemoryPressure) || has(api.CPUPressure) {
		t.Error("pressure without any")
	}
	write("proc/pressure/memory", "some avg10=0.00 avg60=12.50 avg300=0.00 total=1\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=1\n")
	write("proc/pressure/cpu", "some avg10=0.00 avg60=49.00 avg300=0.00 total=1\n")
	if !has(api.MemoryPressure) || has(api.CPUPressure) {
		t.Error("memory stalls were not noticed, or CPU use was taken for trouble")
	}
	write("proc/pressure/memory", "some avg10=0.00 avg60=0.00 avg300=0.00 total=1\n")
	write("proc/meminfo", "MemTotal:  1048576 kB\nMemAvailable:   20000 kB\n")
	if !has(api.MemoryPressure) {
		t.Error("nearly full memory was not noticed")
	}
}

func TestAgentUsageFromBothCgroupVersions(t *testing.T) {
	for name, set := range map[string]func(write func(string, string), cpu string){
		"v1": func(write func(string, string), cpu string) {
			write("proc/7/cgroup", "4:memory:/docker/abc\n3:cpu,cpuacct:/docker/abc\n0::/docker/abc\n")
			write("cg/memory/docker/abc/memory.usage_in_bytes", "629145600\n")
			write("cg/memory/docker/abc/memory.stat", "inactive_file 1\ntotal_inactive_file 104857600\n")
			write("cg/cpuacct/docker/abc/cpuacct.usage", cpu+"000\n")
		},
		"v2": func(write func(string, string), cpu string) {
			write("proc/7/cgroup", "0::/system.slice/docker-abc.scope\n")
			write("cg/system.slice/docker-abc.scope/memory.current", "629145600\n")
			write("cg/system.slice/docker-abc.scope/memory.stat", "anon 1\ninactive_file 104857600\n")
			write("cg/system.slice/docker-abc.scope/cpu.stat", "usage_usec "+cpu+"\nuser_usec 1\n")
		},
	} {
		s, write := fakeKernel(t)
		s.boxes["a"] = boxID{"abc", 7}
		now := time.Now()
		set(write, "1000000")
		s.sample(now)
		if u := s.agent("a"); u != (usage{0, 500}) {
			t.Errorf("%s, first: %+v", name, u)
		}
		set(write, "8500000") // 7.5 s of CPU time in 5 s
		s.sample(now.Add(5 * time.Second))
		if u := s.agent("a"); math.Abs(u.cpus-1.5) > 1e-9 || u.memoryMB != 500 {
			t.Errorf("%s: %+v", name, u)
		}
		s.boxes["a"] = boxID{"def", 7} // the process ID now belongs to something else
		s.sample(now.Add(10 * time.Second))
		if u := s.agent("a"); u != (usage{}) {
			t.Errorf("%s, another process: %+v", name, u)
		}
	}
}

func TestGaugesInAnnouncements(t *testing.T) {
	m := &api.Metrics{CPUPercent: 12, Load: 3.25, MemoryMB: 64000, MemoryUsedMB: 9000, DiskPercent: 86, Conditions: []string{api.DiskPressure, api.CPUPressure}}
	b := beat{Type: typeBeat, ID: hostID{1}, Name: "robo", Gauges: toGauges(m)}
	p := b.encode()
	got, ok := decodeBeat(p)
	if !ok || got != b || !reflect.DeepEqual(got.Gauges.metrics(), m) || len(p) != beatSize+gaugesSize {
		t.Errorf("%d bytes, %+v %v", len(p), got, ok)
	}
	if _, ok := decodeBeat(p[:len(p)-1]); ok {
		t.Error("accepted one that was cut short")
	}
	if (gauges{}).metrics() != nil || toGauges(nil) != (gauges{}) {
		t.Error("figures from nothing")
	}
}
