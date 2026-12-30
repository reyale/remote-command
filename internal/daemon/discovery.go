package daemon

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

// Daemons announce themselves by UDP multicast. The messages are unsigned, so
// they are only a hint of where to connect and never grant anything.
const (
	DefaultDiscovery = "239.255.71.67:7444"

	beatEvery    = 5 * time.Second
	quietAfter   = 15 * time.Second
	forgetAfter  = 24 * time.Hour
	maxHeard     = 64 // so fake announcements cannot fill memory
	beatSize     = 96
	beatVersion  = 1
	typeBeat     = 1
	typeGoodbye  = 2
	statusOK     = 0
	statusPoorly = 1
)

type hostID [16]byte

// beat is one announcement. All numbers are big-endian:
//
//	0 magic "AGCT" | 4 version | 5 type | 6 length (2) | 8 host ID (16)
//	24 HTTPS port (2) | 26 status | 27 reserved | 28 sequence (4) | 32 name (64)
//
// Later versions may only add fields at the end.
type beat struct {
	Type   byte
	ID     hostID
	Port   uint16 // 0 when the daemon has no HTTPS server
	Status byte
	Seq    uint32
	Name   string
}

func (b beat) encode() []byte {
	p := make([]byte, beatSize)
	copy(p, "AGCT")
	p[4], p[5] = beatVersion, b.Type
	binary.BigEndian.PutUint16(p[6:], beatSize)
	copy(p[8:24], b.ID[:])
	binary.BigEndian.PutUint16(p[24:], b.Port)
	p[26] = b.Status
	binary.BigEndian.PutUint32(p[28:], b.Seq)
	copy(p[32:96], b.Name)
	return p
}

// Names are shown on terminals, so nothing but plain host names gets through.
var hostName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func decodeBeat(p []byte) (beat, bool) {
	if len(p) < beatSize || string(p[:4]) != "AGCT" || p[4] < beatVersion {
		return beat{}, false
	}
	if n := int(binary.BigEndian.Uint16(p[6:])); n < beatSize || len(p) < n {
		return beat{}, false
	}
	b := beat{
		Type: p[5], Port: binary.BigEndian.Uint16(p[24:]), Status: p[26],
		Seq: binary.BigEndian.Uint32(p[28:]), Name: strings.TrimRight(string(p[32:96]), "\x00"),
	}
	copy(b.ID[:], p[8:24])
	return b, (b.Type == typeBeat || b.Type == typeGoodbye) && hostName.MatchString(b.Name)
}

// openHostID loads this host's random ID, creating it the first time.
func openHostID(home string) (hostID, error) {
	var id hostID
	path := filepath.Join(home, "host-id")
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		rand.Read(id[:])
		return id, writeFile(path, []byte(hex.EncodeToString(id[:])+"\n"))
	}
	if err != nil {
		return id, err
	}
	raw, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(raw) != len(id) {
		return id, fmt.Errorf("%s is damaged", path)
	}
	copy(id[:], raw)
	return id, nil
}

type heard struct {
	beat
	ip   net.IP
	last time.Time
	gone bool // said goodbye
}

type discovery struct {
	d     *Daemon
	id    hostID
	group *net.UDPAddr // nil when discovery is off

	mu    sync.Mutex
	hosts map[hostID]heard
}

func openDiscovery(d *Daemon) (*discovery, error) {
	s := &discovery{d: d, hosts: map[hostID]heard{}}
	if d.cfg.Discovery != "off" {
		a, err := net.ResolveUDPAddr("udp4", d.cfg.Discovery)
		if err != nil {
			return nil, err
		}
		if !a.IP.IsMulticast() {
			return nil, fmt.Errorf("%s is not a multicast address", a.IP)
		}
		s.group = a
	}
	var err error
	s.id, err = openHostID(d.cfg.Home)
	return s, err
}

func (s *discovery) hear(b beat, ip net.IP, now time.Time) {
	if b.ID == s.id || !isPrivate(ip) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, h := range s.hosts {
		if now.Sub(h.last) > forgetAfter {
			delete(s.hosts, id)
		}
	}
	old, known := s.hosts[b.ID]
	if b.Type == typeGoodbye {
		if known {
			old.gone = true
			s.hosts[b.ID] = old
		}
		return
	}
	if !known && len(s.hosts) >= maxHeard {
		return
	}
	s.hosts[b.ID] = heard{beat: b, ip: ip, last: now}
}

// Hosts lists this host first, then the ones heard on the network.
func (s *discovery) Hosts(now time.Time) []api.Host {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []api.Host
	for _, h := range s.hosts {
		st := "not linked"
		if h.gone || now.Sub(h.last) > quietAfter {
			st = "offline"
		}
		out = append(out, api.Host{ID: hex.EncodeToString(h.ID[:]), Name: h.Name, Address: h.ip.String(),
			Port: int(h.Port), Status: st, Degraded: h.Status != statusOK, LastSeen: h.last})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	self := api.Host{ID: hex.EncodeToString(s.id[:]), Name: s.d.host, Self: true, Status: "this host",
		Port: s.d.web.httpsPort(), Degraded: s.d.lowDisk(), LastSeen: now}
	for _, ip := range hostIPs() {
		if ip.To4() != nil && !ip.IsLoopback() {
			self.Address = ip.String()
			break
		}
	}
	return append([]api.Host{self}, out...)
}

// lowDisk reports whether the disk with agentctl's files is nearly full.
func (d *Daemon) lowDisk() bool {
	var st syscall.Statfs_t
	return syscall.Statfs(d.cfg.Home, &st) == nil && st.Blocks > 0 && st.Bavail*20 < st.Blocks
}

// run announces this host and listens for others until ctx ends.
func (s *discovery) run(ctx context.Context) {
	if s.group == nil {
		return
	}
	conns := map[string]*net.UDPConn{} // by interface and address
	var readers sync.WaitGroup
	var seq uint32
	send := func(typ byte) {
		st := byte(statusOK)
		if s.d.lowDisk() {
			st = statusPoorly
		}
		seq++
		p := beat{Type: typ, ID: s.id, Port: uint16(s.d.web.httpsPort()), Status: st, Seq: seq, Name: s.d.host}.encode()
		for _, c := range conns {
			c.WriteToUDP(p, s.group) // best effort: the next one is seconds away
		}
	}
	last := ""
	refresh := func() {
		// Networks come and go, for example when Wi-Fi reconnects.
		now := homeNets()
		for k, c := range conns {
			if _, ok := now[k]; !ok {
				c.Close()
				delete(conns, k)
			}
		}
		for k, ifi := range now {
			if conns[k] != nil {
				continue
			}
			c, err := joinGroup(&ifi, s.group)
			if err != nil {
				if err.Error() != last { // once, not every five seconds
					last = err.Error()
					log.Printf("discovery on %s: %v", ifi.Name, err)
				}
				continue
			}
			conns[k] = c
			readers.Go(func() { s.listen(c) })
		}
	}
	tick := time.NewTicker(beatEvery)
	defer tick.Stop()
	for {
		refresh()
		send(typeBeat)
		select {
		case <-ctx.Done():
			send(typeGoodbye)
			for _, c := range conns {
				c.Close()
			}
			readers.Wait()
			return
		case <-tick.C:
		}
	}
}

func (s *discovery) listen(c *net.UDPConn) {
	buf := make([]byte, 2048)
	for {
		n, from, err := c.ReadFromUDP(buf)
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			time.Sleep(time.Second) // such as the network going down
			continue
		}
		if b, ok := decodeBeat(buf[:n]); ok {
			s.hear(b, from.IP, time.Now())
		}
	}
}

func joinGroup(ifi *net.Interface, group *net.UDPAddr) (*net.UDPConn, error) {
	c, err := net.ListenMulticastUDP("udp4", ifi, group)
	if err != nil {
		return nil, err
	}
	// Go turns this off; several daemons on one machine need it to hear each other.
	raw, err := c.SyscallConn()
	if err == nil {
		cerr := raw.Control(func(fd uintptr) {
			err = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_LOOP, 1)
		})
		err = errors.Join(err, cerr)
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// homeNets are the interfaces to use, keyed by name and address so that a
// changed address counts as a new one.
func homeNets() map[string]net.Interface {
	out := map[string]net.Interface{}
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if i.Flags&net.FlagMulticast == 0 || !outward(i) {
			continue
		}
		as, _ := i.Addrs()
		for _, a := range as {
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && isPrivate(n.IP) {
				out[i.Name+" "+n.IP.String()] = i
				break
			}
		}
	}
	return out
}
