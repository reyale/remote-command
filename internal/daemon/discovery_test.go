package daemon

import (
	"context"
	"encoding/hex"
	"net"
	"testing"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

func TestBeatLayout(t *testing.T) {
	b := beat{Type: typeBeat, ID: hostID{0xaa, 15: 0xbb}, Port: 7443, Status: statusPoorly, Seq: 0x01020304, Name: "robo"}
	p := b.encode()
	want := "41474354" + "01" + "01" + "0060" + "aa0000000000000000000000000000bb" + "1d13" + "01" + "00" + "01020304" + "726f626f"
	if len(p) != 96 || hex.EncodeToString(p[:36]) != want {
		t.Fatalf("%d bytes: %x", len(p), p)
	}
	if got, ok := decodeBeat(p); !ok || got != b {
		t.Errorf("decoded %+v %v", got, ok)
	}
	longer := append(p, 1, 2, 3, 4) // a later version with another field
	longer[4], longer[7] = 2, 100
	if got, ok := decodeBeat(longer); !ok || got != b {
		t.Errorf("a newer, longer message was refused: %+v %v", got, ok)
	}
}

func TestBadBeatsAreDropped(t *testing.T) {
	good := beat{Type: typeBeat, Name: "robo"}.encode()
	change := func(f func(p []byte)) []byte {
		p := append([]byte{}, good...)
		f(p)
		return p
	}
	for name, p := range map[string][]byte{
		"empty":             nil,
		"cut short":         good[:95],
		"wrong magic":       change(func(p []byte) { p[0] = 'X' }),
		"length too long":   change(func(p []byte) { p[7] = 97 }),
		"length too short":  change(func(p []byte) { p[7] = 95 }),
		"unknown type":      change(func(p []byte) { p[5] = 9 }),
		"terminal escape":   beat{Type: typeBeat, Name: "a\x1b[2J"}.encode(),
		"no name":           beat{Type: typeBeat}.encode(),
		"zero inside name":  beat{Type: typeBeat, Name: "a\x00b"}.encode(),
		"newline in name":   beat{Type: typeBeat, Name: "a\nb"}.encode(),
		"space in the name": beat{Type: typeBeat, Name: "a b"}.encode(),
	} {
		if _, ok := decodeBeat(p); ok {
			t.Errorf("accepted: %s", name)
		}
	}
}

func FuzzDecodeBeat(f *testing.F) {
	f.Add(beat{Type: typeBeat, Name: "robo"}.encode())
	f.Add(beat{Type: typeBeat, Name: "robo", Gauges: gauges{CPU: 255, MemoryMB: 1, UsedMB: 9}}.encode())
	f.Fuzz(func(t *testing.T, p []byte) {
		if b, ok := decodeBeat(p); ok && !hostName.MatchString(b.Name) {
			t.Errorf("bad name %q", b.Name)
		} else if m := b.Gauges.metrics(); ok && m != nil && (m.CPUPercent > 100 || m.DiskPercent > 100 || m.MemoryUsedMB > m.MemoryMB) {
			t.Errorf("impossible figures: %+v", m)
		}
	})
}

func TestHeardHosts(t *testing.T) {
	d := newDaemon(t)
	s, now, home := d.found, time.Now(), net.IPv4(192, 168, 1, 9)
	robo := beat{Type: typeBeat, ID: hostID{1}, Name: "robo", Port: 7443}
	status := func(at time.Time) string {
		for _, h := range s.Hosts(at) {
			if h.Name == "robo" {
				return h.Status
			}
		}
		return ""
	}
	s.hear(robo, net.IPv4(8, 8, 8, 8), now)
	s.hear(beat{Type: typeBeat, ID: s.id, Name: "me"}, home, now)
	if hs := s.Hosts(now); len(hs) != 1 || !hs[0].Self {
		t.Fatalf("a public address or this host itself was listed: %+v", hs)
	}
	s.hear(robo, home, now)
	if got := status(now); got != "not linked" {
		t.Errorf("heard: %q", got)
	}
	if got := status(now.Add(16 * time.Second)); got != "offline" {
		t.Errorf("quiet: %q", got)
	}
	bye := robo
	bye.Type = typeGoodbye
	s.hear(bye, home, now)
	if got := status(now); got != "offline" {
		t.Errorf("after goodbye: %q", got)
	}
	s.hear(robo, home, now)
	if got := status(now); got != "not linked" {
		t.Errorf("back again: %q", got)
	}
	for i := range 500 {
		s.hear(beat{Type: typeBeat, ID: hostID{2, byte(i), byte(i >> 8)}, Name: "fake"}, home, now)
	}
	if n := len(s.hosts); n != maxHeard {
		t.Errorf("%d hosts after a flood", n)
	}
	if status(now) == "" {
		t.Error("a flood pushed out a known host")
	}
	s.hear(beat{Type: typeBeat, ID: hostID{3}, Name: "new"}, home, now.Add(25*time.Hour))
	if n := len(s.hosts); n != 1 {
		t.Errorf("%d hosts a day later", n)
	}
}

func TestHostIDIsKept(t *testing.T) {
	home := t.TempDir()
	a, err := openHostID(home)
	b, err2 := openHostID(home)
	if err != nil || err2 != nil || a != b || a == (hostID{}) {
		t.Errorf("%x %v, %x %v", a, err, b, err2)
	}
}

// Two daemons on this machine must find each other over the real network.
func TestDaemonsFindEachOther(t *testing.T) {
	if len(homeNets()) == 0 {
		t.Skip("no home network here")
	}
	ctx, cancel := context.WithCancel(t.Context())
	start := func(name string, ctx context.Context) (*Daemon, chan struct{}) {
		d := newDaemon(t)
		d.host = name
		d.found.group = &net.UDPAddr{IP: net.IPv4(239, 255, 71, 68), Port: 17445} // away from real daemons
		done := make(chan struct{})
		go func() { d.found.run(ctx); close(done) }()
		return d, done
	}
	a, _ := start("one", t.Context())
	b, stopped := start("two", ctx)
	wait := func(d *Daemon, name, status string) {
		t.Helper()
		var hs []api.Host
		for end := time.Now().Add(12 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			hs = d.found.Hosts(time.Now())
			for _, h := range hs {
				if h.Name == name && h.Status == status {
					return
				}
			}
		}
		t.Errorf("%s never saw %s as %s: %+v", d.host, name, status, hs)
	}
	wait(a, "two", "not linked")
	wait(b, "one", "not linked")
	cancel()
	<-stopped
	wait(a, "two", "offline")
}
