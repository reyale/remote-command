package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

// Linked hosts share one root certificate and its key. A host proves that it is
// linked with a certificate it signed itself, named after its host ID, so a
// faked announcement cannot lead a command to the wrong machine.
const (
	peerDomain = ".agentctl.internal"
	joinPath   = "/v1/admit"

	codePrefix   = "agct1-"
	codeLife     = 15 * time.Minute
	checkEvery   = 5 * time.Second
	checkTimeout = 4 * time.Second
	retryUnknown = time.Minute
	maxLinked    = 64
	maxReply     = 16 << 20
)

type linkedHost struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Addr string `json:"addr"`
	Port int    `json:"port"`
}

func (h linkedHost) ok() bool {
	ip := net.ParseIP(h.Addr)
	return len(h.ID) == 32 && hostName.MatchString(h.Name) && ip != nil && isPrivate(ip) && h.Port > 0 && h.Port < 65536
}

// linkState is saved to disk.
type linkState struct {
	Root  []byte                `json:"root"` // shared certificate and key, PEM
	Hosts map[string]linkedHost `json:"hosts"`
}

// contact is what is known about a linked host right now.
type contact struct {
	status   string
	version  api.Version
	last     time.Time // last reply
	agents   []api.Agent
	rev      int64 // the host's own clock when it listed them
	heard    int64 // the same for the last broadcast since then
	updated  time.Time
	memoryMB int64
	metrics  *api.Metrics
	cpus     int
	clusters []api.NodeAgents
}

type links struct {
	d       *Daemon
	path    string
	version api.Version // what this host says it is
	wake    chan struct{}

	changing sync.Mutex // one join, leave or new key at a time

	mu       sync.Mutex
	state    *linkState // nil when not linked
	auth     *authority // from state, or this host's own
	codes    map[[32]byte]time.Time
	contacts map[string]*contact
	clients  map[string]*http.Client
	maybe    map[string]linkedHost // told about by linked hosts, not verified yet
	tried    map[string]time.Time
}

func openLinks(d *Daemon) (*links, error) {
	l := &links{d: d, version: Version(), path: filepath.Join(d.cfg.Home, "links.json"), wake: make(chan struct{}, 1)}
	l.reset()
	b, err := os.ReadFile(l.path)
	if errors.Is(err, fs.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	var s linkState
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, err
	}
	if s.Hosts == nil {
		s.Hosts = map[string]linkedHost{}
	}
	if l.auth, err = parseAuthority(s.Root, d.node, l.id()); err != nil {
		return nil, err
	}
	l.state = &s
	return l, nil
}

func (l *links) id() string { return fmt.Sprintf("%x", l.d.found.id[:]) }

// reset drops everything learned with the previous key. The caller holds mu.
func (l *links) reset() {
	for _, c := range l.clients {
		c.CloseIdleConnections()
	}
	l.auth = nil
	l.codes = map[[32]byte]time.Time{}
	l.contacts = map[string]*contact{}
	l.clients = map[string]*http.Client{}
	l.maybe = map[string]linkedHost{}
	l.tried = map[string]time.Time{}
}

// replace saves a new state and starts afresh with it; nil means not linked.
func (l *links) replace(s *linkState) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if s == nil {
		if err := os.Remove(l.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	} else if err := l.save(s); err != nil {
		return err
	}
	l.reset()
	l.state = s
	return nil
}

func (l *links) save(s *linkState) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return writeFile(l.path, b)
}

func (l *links) active() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.state != nil
}

// authority signs this host's certificate, with the shared root once linked.
func (l *links) authority() (*authority, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.auth != nil {
		return l.auth, nil
	}
	var err error
	if l.state != nil {
		l.auth, err = parseAuthority(l.state.Root, l.d.node, l.id())
	} else {
		l.auth, err = openAuthority(l.d.cfg.Home, l.d.node, l.id())
	}
	return l.auth, err
}

func (l *links) certificate(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
	a, err := l.authority()
	if err != nil {
		return nil, err
	}
	return a.certificate(h)
}

func (a *authority) pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(a.cert)
	return p
}

// serverConfig asks for a certificate only on connections meant for a linked
// host, so browsers are never asked for one.
func (l *links) serverConfig(h *tls.ClientHelloInfo) (*tls.Config, error) {
	if !strings.HasSuffix(h.ServerName, peerDomain) {
		return nil, nil
	}
	if !l.active() {
		return nil, errors.New("not linked")
	}
	a, err := l.authority()
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		GetCertificate: a.certificate, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: a.pool(),
		MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"}, SessionTicketsDisabled: true,
	}, nil
}

func (l *links) poke() {
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// ---- Joining

// code makes a one-time code. It holds a secret, the root's fingerprint and
// this host's addresses.
func (l *links) code() (api.LinkCode, error) {
	l.changing.Lock()
	defer l.changing.Unlock()
	a, err := l.authority()
	if err != nil {
		return api.LinkCode{}, err
	}
	if !l.active() {
		if err := l.replace(&linkState{Root: a.pem, Hosts: map[string]linkedHost{}}); err != nil {
			return api.LinkCode{}, err
		}
	}
	if err := l.d.web.start(); err != nil {
		return api.LinkCode{}, fmt.Errorf("opening the HTTPS port: %w", err)
	}
	secret := make([]byte, 16)
	rand.Read(secret)
	fp := sha256.Sum256(a.cert.Raw)
	b := append(slices.Clone(secret), fp[:]...)
	b = binary.BigEndian.AppendUint16(b, uint16(l.d.web.httpsPort()))
	ips := l.d.web.reachable()
	if len(ips) == 0 {
		return api.LinkCode{}, badf("this host is not on a network")
	}
	for _, ip := range ips[:min(len(ips), 8)] {
		b = append(b, ip.To4()...)
	}
	now := time.Now()
	c := api.LinkCode{Code: codePrefix + base64.RawURLEncoding.EncodeToString(b), Expires: now.Add(codeLife)}
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, exp := range l.codes {
		if now.After(exp) {
			delete(l.codes, k)
		}
	}
	l.codes[sha256.Sum256(secret)] = c.Expires
	return c, nil
}

type admitRequest struct {
	Secret []byte `json:"secret"`
	ID     string `json:"id"`
	Name   string `json:"name"`
}

type admitReply struct {
	Root     []byte       `json:"root"`
	Password webPassword  `json:"password"`
	Notify   notifyTarget `json:"notify"`
	Host     linkedHost   `json:"host"` // the one that made the code; address and port left out
	Others   []linkedHost `json:"others"`
}

// admit hands the shared key to a host that has a valid code.
func (l *links) admit(w http.ResponseWriter, r *http.Request) {
	q, err := decode[admitRequest](r)
	if err != nil {
		reply(w, nil, err)
		return
	}
	pw := l.d.web.password()
	l.mu.Lock()
	k := sha256.Sum256(q.Secret)
	exp, ok := l.codes[k]
	if !ok || time.Now().After(exp) || l.state == nil {
		l.mu.Unlock()
		status(w, http.StatusForbidden, errors.New("this code is wrong, expired or already used; make a new one with: agentctl hosts link"))
		return
	}
	out := admitReply{Root: l.state.Root, Password: pw, Notify: l.d.notify.target(), Host: linkedHost{ID: l.id(), Name: l.d.node}}
	clash := q.Name == l.d.node || q.ID == l.id()
	for _, h := range l.state.Hosts {
		clash = clash || (h.Name == q.Name && h.ID != q.ID)
		out.Others = append(out.Others, h)
	}
	switch {
	case !hostName.MatchString(q.Name) || len(q.ID) != 32:
		err = badf("that host's name or ID is not valid")
	case clash:
		err = badf("a host called %q is already linked; host names must differ", q.Name)
	case len(l.state.Hosts) >= maxLinked:
		err = badf("too many linked hosts")
	default:
		delete(l.codes, k)
	}
	l.mu.Unlock()
	if err == nil {
		log.Printf("%s joined with a code", q.Name)
	}
	reply(w, out, err)
}

func parseCode(s string) (secret, fingerprint []byte, addrs []string, err error) {
	raw, ok := strings.CutPrefix(strings.TrimSpace(s), codePrefix)
	b, derr := base64.RawURLEncoding.DecodeString(raw)
	if !ok || derr != nil || len(b) < 54 || (len(b)-50)%4 != 0 || len(b) > 50+8*4 {
		return nil, nil, nil, badf("that is not a link code; make one on the other host with: agentctl hosts link")
	}
	port := strconv.Itoa(int(binary.BigEndian.Uint16(b[48:])))
	for i := 50; i < len(b); i += 4 {
		if ip := net.IP(b[i : i+4]); isPrivate(ip) {
			addrs = append(addrs, net.JoinHostPort(ip.String(), port))
		}
	}
	if len(addrs) == 0 {
		return nil, nil, nil, badf("the link code has no home network address in it")
	}
	return b[:16], b[16:48], addrs, nil
}

// join links this host using a code from another one, and returns its name.
func (l *links) join(ctx context.Context, code string) (string, error) {
	l.changing.Lock()
	defer l.changing.Unlock()
	if l.active() {
		return "", badf("this host is already linked; to move it, first run: agentctl hosts leave")
	}
	secret, fp, addrs, err := parseCode(code)
	if err != nil {
		return "", err
	}
	// The secret is only sent once the other side has shown a certificate from
	// the root named in the code.
	client := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true,
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true, VerifyConnection: func(cs tls.ConnectionState) error {
			for _, c := range cs.PeerCertificates {
				if sum := sha256.Sum256(c.Raw); subtle.ConstantTimeCompare(sum[:], fp) == 1 {
					roots := x509.NewCertPool()
					roots.AddCert(c)
					_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: roots})
					return err
				}
			}
			return errors.New("it is not the host that made this code")
		}},
	}}
	body, err := json.Marshal(admitRequest{secret, l.id(), l.d.node})
	if err != nil {
		return "", err
	}
	var (
		a    admitReply
		from string
		errs []error
	)
	for _, addr := range addrs {
		code, b, err := post(ctx, client, "https://"+addr+joinPath, body)
		if err == nil && code != http.StatusOK {
			return "", badf("%s", message(b, code))
		}
		if err == nil {
			err = json.Unmarshal(b, &a)
		}
		if err == nil {
			from = addr
			break
		}
		errs = append(errs, err)
	}
	if from == "" {
		return "", badf("could not join: %v", errors.Join(errs...))
	}
	got, err := parseAuthority(a.Root, l.d.node, l.id())
	if err != nil {
		return "", err
	}
	if sum := sha256.Sum256(got.cert.Raw); !bytes.Equal(sum[:], fp) {
		return "", errors.New("the other host sent the wrong key")
	}
	host, port, _ := net.SplitHostPort(from)
	a.Host.Addr = host
	a.Host.Port, _ = strconv.Atoi(port)
	s := &linkState{Root: a.Root, Hosts: map[string]linkedHost{}}
	if !a.Host.ok() {
		return "", errors.New("the other host sent an invalid name")
	}
	s.Hosts[a.Host.ID] = a.Host
	if err := l.replace(s); err != nil {
		return "", err
	}
	l.hint(a.Others)
	if err := l.d.web.adopt(a.Password, true); err != nil {
		log.Printf("taking over the website password: %v", err)
	}
	if err := l.d.notify.adopt(a.Notify, true); err != nil {
		log.Printf("taking over the notification settings: %v", err)
	}
	if err := l.d.web.start(); err != nil {
		return "", fmt.Errorf("linked, but the HTTPS port did not open, so other hosts cannot reach this one: %w", err)
	}
	l.checkAll(ctx) // so both sides are up to date when the command returns
	l.d.found.poke()
	return a.Host.Name, nil
}

// leave deletes the shared key from this host.
func (l *links) leave(ctx context.Context) error {
	l.changing.Lock()
	defer l.changing.Unlock()
	if !l.active() {
		return badf("this host is not linked")
	}
	var all sync.WaitGroup
	for _, h := range l.known() {
		all.Go(func() { // best effort: the others also notice by themselves
			ctx, cancel := context.WithTimeout(ctx, checkTimeout)
			defer cancel()
			l.send(ctx, h, "POST", "/v1/peer/leave", nil)
		})
	}
	all.Wait()
	if err := l.dropOwnRoot(); err != nil {
		return err
	}
	if err := l.replace(nil); err != nil {
		return err
	}
	return l.d.web.settle()
}

// newKey shuts out every other host. They must be linked again.
func (l *links) newKey() error {
	l.changing.Lock()
	defer l.changing.Unlock()
	if !l.active() {
		return badf("this host is not linked")
	}
	root, err := newRoot(l.d.node)
	if err != nil {
		return err
	}
	if err := l.dropOwnRoot(); err != nil {
		return err
	}
	return l.replace(&linkState{Root: root, Hosts: map[string]linkedHost{}})
}

// dropOwnRoot deletes this host's own root if the shared one came from it.
// Otherwise the hosts would go on trusting each other.
func (l *links) dropOwnRoot() error {
	path := rootPath(l.d.cfg.Home)
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	l.mu.Lock()
	same := l.state != nil && bytes.Equal(b, l.state.Root)
	l.mu.Unlock()
	if !same {
		return nil
	}
	return os.Remove(path)
}

// forget takes a host that is gone off the list. It still has the key.
func (l *links) forget(name string) error {
	h, self, err := l.find(name)
	if err != nil {
		return err
	}
	if self {
		return badf("that is this host; to unlink it, run: agentctl hosts leave")
	}
	l.mu.Lock()
	c := l.contacts[h.ID]
	up := c != nil && c.status == "online"
	l.mu.Unlock()
	if up {
		return badf("%s is online; run agentctl hosts leave on it instead", h.Name)
	}
	return l.drop(h.ID)
}

func (l *links) drop(id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.state == nil {
		return nil
	}
	old, ok := l.state.Hosts[id]
	if !ok {
		return nil
	}
	delete(l.state.Hosts, id)
	if err := l.save(l.state); err != nil {
		l.state.Hosts[id] = old
		return err
	}
	delete(l.contacts, id)
	delete(l.clients, id)
	l.tried[id] = time.Now()
	return nil
}

// ---- Keeping in touch

type checkMessage struct {
	Host     linkedHost   `json:"host"` // address left out
	Version  api.Version  `json:"version"`
	Password webPassword  `json:"password"`
	Notify   notifyTarget `json:"notify"`
	Recipes  []recipeHead `json:"recipes"`
	Others   []linkedHost `json:"others"`
	// Only in replies.
	Agents   []api.Agent `json:"agents"`
	Error    string      `json:"error,omitempty"`
	Rev      int64       `json:"rev"`
	MemoryMB int64       `json:"memory_mb"`
	CPUs     int         `json:"cpus"`

	Metrics  *api.Metrics     `json:"metrics,omitempty"`
	Clusters []api.NodeAgents `json:"clusters,omitempty"` // that the host manages
}

func (l *links) greeting() checkMessage {
	return checkMessage{
		Host:    linkedHost{ID: l.id(), Name: l.d.node, Port: l.d.web.httpsPort()},
		Version: l.version, Password: l.d.web.password(), Notify: l.d.notify.target(), Others: l.known(),
		Recipes: l.d.recipes.heads(),
	}
}

func (l *links) known() []linkedHost {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []linkedHost
	if l.state != nil {
		for _, h := range l.state.Hosts {
			out = append(out, h)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// learn records a host that has proved it holds the key.
func (l *links) learn(root []byte, h linkedHost) {
	if !h.ok() || h.ID == l.id() {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.state == nil || !bytes.Equal(l.state.Root, root) {
		return // the key changed meanwhile
	}
	old, ok := l.state.Hosts[h.ID]
	if old == h || (!ok && len(l.state.Hosts) >= maxLinked) {
		return
	}
	l.state.Hosts[h.ID] = h
	delete(l.maybe, h.ID)
	if !ok {
		l.poke() // call it back right away
	}
	if err := l.save(l.state); err != nil {
		log.Printf("saving the linked hosts: %v", err)
	}
}

// hint notes hosts that another host knows, for networks where announcements
// do not get through.
func (l *links) hint(hs []linkedHost) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.state == nil {
		return
	}
	for _, h := range hs {
		if _, known := l.state.Hosts[h.ID]; h.ok() && !known && h.ID != l.id() && len(l.maybe) < maxLinked {
			l.maybe[h.ID] = h
		}
	}
}

func (l *links) run(ctx context.Context) {
	tick := time.NewTicker(checkEvery)
	defer tick.Stop()
	for {
		l.checkAll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-l.wake:
			// Announcements can be faked, so do not let them cause a rush.
			time.Sleep(200 * time.Millisecond)
		}
	}
}

// checkAll calls every linked host, and now and then any host that might be.
func (l *links) checkAll(ctx context.Context) {
	if !l.active() {
		return
	}
	todo := l.known()
	have := map[string]bool{l.id(): true}
	for _, h := range todo {
		have[h.ID] = true
	}
	now := time.Now()
	try := func(h linkedHost) {
		l.mu.Lock()
		defer l.mu.Unlock()
		if !have[h.ID] && h.ok() && now.Sub(l.tried[h.ID]) > retryUnknown {
			have[h.ID] = true
			l.tried[h.ID] = now
			todo = append(todo, h)
		}
	}
	for _, h := range l.d.found.nearby() {
		try(h)
	}
	l.mu.Lock()
	var maybe []linkedHost
	for _, h := range l.maybe {
		maybe = append(maybe, h)
	}
	for id, t := range l.tried {
		if now.Sub(t) > time.Hour {
			delete(l.tried, id)
		}
	}
	l.mu.Unlock()
	for _, h := range maybe {
		try(h)
	}
	var all sync.WaitGroup
	for _, h := range todo {
		all.Go(func() { l.check(ctx, h) })
	}
	all.Wait()
}

// check exchanges news with one host and records how that went.
func (l *links) check(ctx context.Context, h linkedHost) {
	a, err := l.authority()
	if err != nil {
		return
	}
	body, err := json.Marshal(l.greeting())
	if err != nil {
		return
	}
	// Its address may have changed since the last contact.
	places := []linkedHost{h}
	b, fresh := l.d.found.get(h.ID)
	if fresh && b.Port != 0 {
		p := h
		p.Addr, p.Port = b.ip.String(), int(b.Port)
		if p != h {
			places = []linkedHost{p, h}
		}
	}
	var m checkMessage
	for _, p := range places {
		tctx, cancel := context.WithTimeout(ctx, checkTimeout)
		var code int
		var out []byte
		code, out, err = l.send(tctx, p, "POST", "/v1/peer/check", body)
		cancel()
		if err == nil && code != http.StatusOK {
			err = errNotLinked
		}
		if err == nil {
			err = json.Unmarshal(out, &m)
		}
		if err == nil {
			h.Addr, h.Port = p.Addr, p.Port
			break
		}
	}
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		l.mu.Lock()
		defer l.mu.Unlock()
		if c := l.contacts[h.ID]; c != nil {
			c.status = trouble(err, fresh)
		} else if l.state != nil {
			if _, known := l.state.Hosts[h.ID]; known {
				l.contacts[h.ID] = &contact{status: trouble(err, fresh)}
			}
		}
		return
	}
	if hostName.MatchString(m.Host.Name) {
		h.Name = m.Host.Name
	}
	l.learn(a.pem, h)
	if m.Version = clean(m.Version); !compatible(l.version, m.Version) {
		l.setIncompatible(h, m.Version)
		return
	}
	l.hint(m.Others)
	if err := l.d.web.adopt(m.Password, false); err != nil {
		log.Printf("password from %s: %v", h.Name, err)
	}
	if err := l.d.notify.adopt(m.Notify, false); err != nil {
		log.Printf("notification settings from %s: %v", h.Name, err)
	}
	l.fetchRecipes(ctx, h, m.Recipes) // the other host fetches ours at its own next check
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.state == nil {
		return
	}
	if _, known := l.state.Hosts[h.ID]; !known {
		return
	}
	c := l.contacts[h.ID]
	if c == nil {
		c = &contact{}
		l.contacts[h.ID] = c
	}
	if c.version.Build != m.Version.Build && m.Version.Build != "" {
		log.Printf("%s runs agentctl %s", h.Name, m.Version.Build)
	}
	c.version = m.Version
	c.status, c.last, c.memoryMB, c.cpus, c.metrics = "online", time.Now(), m.MemoryMB, m.CPUs, m.Metrics
	c.clusters = m.Clusters[:min(len(m.Clusters), maxLinked)]
	if m.Error == "" && c.newer(m.Rev) {
		c.agents, c.rev, c.updated, c.heard = m.Agents, m.Rev, c.last, 0
	}
}

// setIncompatible keeps what was known of a host's agents, but as out of reach.
func (l *links) setIncompatible(h linkedHost, v api.Version) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.state == nil {
		return
	}
	if _, known := l.state.Hosts[h.ID]; !known {
		return
	}
	c := l.contacts[h.ID]
	if c == nil {
		c = &contact{}
		l.contacts[h.ID] = c
	}
	if c.status != statusIncompatible {
		log.Printf("%s runs agentctl%s, which does not work with the one here", h.Name, buildNote(v))
	}
	c.status, c.version, c.last = statusIncompatible, v, time.Now()
}

var errNotLinked = errors.New("it is not linked with this host any more")

func trouble(err error, fresh bool) string {
	var cert *tls.CertificateVerificationError
	var alert tls.AlertError
	var op *net.OpError
	switch {
	case errors.Is(err, errNotLinked), errors.As(err, &cert), errors.As(err, &alert),
		errors.As(err, &op) && op.Op == "remote error":
		return "not linked"
	case fresh:
		return "unreachable"
	}
	return "offline"
}

// newer guards against messages that arrive out of order. After a while anything
// goes, in case the other host's clock was set back.
func (c *contact) newer(rev int64) bool {
	return rev > c.rev || time.Since(c.updated) > quietAfter
}

// heardStatus applies a broadcast status to a linked host. The details that are
// not in it come with the next check, which also undoes a faked one.
func (l *links) heardStatus(id string, rev int64, as []api.Agent) {
	l.mu.Lock()
	defer l.mu.Unlock()
	c := l.contacts[id]
	if c == nil || c.status != "online" || rev <= max(c.rev, c.heard) {
		return
	}
	old := map[string]api.Agent{}
	for _, a := range c.agents {
		old[a.Name] = a
	}
	var out []api.Agent
	for _, a := range as {
		o, ok := old[a.Name]
		if !ok || (o.Auth == "" && a.State != "needs setup") {
			l.poke() // added or signed in just now, so get the details
		}
		if ok {
			o.State, o.On, o.RemoteControl, o.Activity = a.State, a.On, a.RemoteControl, a.Activity
			o.UsedCPUs, o.UsedMemoryMB = a.UsedCPUs, a.UsedMemoryMB
			a = o
		}
		out = append(out, a)
	}
	c.agents, c.heard = out, rev
}

// hosts lists the linked hosts for display.
func (l *links) hosts() []api.Node {
	var out []api.Node
	for _, h := range l.known() {
		b, fresh := l.d.found.get(h.ID)
		x := api.Node{ID: h.ID, Target: h.ID, Name: h.Name, Address: h.Addr, Port: h.Port, Linked: true, Status: "connecting"}
		l.mu.Lock()
		if c := l.contacts[h.ID]; c != nil {
			x.Status, x.LastSeen, x.Metrics = c.status, c.last, c.metrics
			if v := c.version; c.status == "online" || c.status == statusIncompatible {
				x.Version = &v
			}
		}
		l.mu.Unlock()
		if b.last.After(x.LastSeen) {
			x.LastSeen = b.last
		}
		x.Degraded = fresh && b.Status != statusOK
		if m := b.Gauges.metrics(); fresh && m != nil {
			x.Metrics = m
		}
		if x.Status != "online" {
			x.Metrics = nil // old figures would mislead
		}
		out = append(out, x)
	}
	return out
}

// All lists every node that can be managed from here, with its agents.
func (d *Daemon) All(ctx context.Context) []api.NodeAgents {
	var out []api.NodeAgents
	for _, h := range d.found.Nodes(time.Now()) {
		x := api.NodeAgents{Node: h, Agents: []api.Agent{}}
		if k := d.clusters.find(h.ID); k != nil {
			out = append(out, k.cluster.report(ctx))
		} else if k, ok := d.links.findCluster(h.ID); ok {
			k.Agents = append(x.Agents, k.Agents...)
			out = append(out, k.NodeAgents)
		} else if h.Self {
			x.MemoryMB, x.CPUs, x.Updated = d.hostMB, d.hostCPUs, time.Now()
			as, err := d.List(ctx)
			if err != nil {
				x.Error = err.Error()
			} else {
				x.Agents = as
			}
			out = append(out, x)
		} else if h.Linked {
			d.links.mu.Lock()
			if c := d.links.contacts[h.ID]; c != nil {
				x.MemoryMB, x.CPUs, x.Updated = c.memoryMB, c.cpus, c.updated
				x.Agents = append(x.Agents, c.agents...)
			}
			d.links.mu.Unlock()
			out = append(out, x)
		}
	}
	return out
}

// ---- Calling other hosts

func (l *links) client(h linkedHost) (*http.Client, error) {
	a, err := l.authority()
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.state == nil || l.auth != a {
		return nil, badf("this host is not linked")
	}
	if c := l.clients[h.ID]; c != nil {
		return c, nil
	}
	c := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			DialContext:         (&net.Dialer{Timeout: checkTimeout}).DialContext,
			TLSHandshakeTimeout: checkTimeout,
			IdleConnTimeout:     time.Minute,
			TLSClientConfig: &tls.Config{
				RootCAs: a.pool(), ServerName: h.ID + peerDomain, MinVersion: tls.VersionTLS13,
				GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return a.certificate(nil) },
			},
		},
	}
	l.clients[h.ID] = c
	return c, nil
}

func (l *links) send(ctx context.Context, h linkedHost, method, path string, body []byte) (int, []byte, error) {
	c, err := l.client(h)
	if err != nil {
		return 0, nil, err
	}
	return request(ctx, c, method, "https://"+net.JoinHostPort(h.Addr, strconv.Itoa(h.Port))+path, body)
}

func post(ctx context.Context, c *http.Client, url string, body []byte) (int, []byte, error) {
	return request(ctx, c, "POST", url, body)
}

func request(ctx context.Context, c *http.Client, method, url string, body []byte) (int, []byte, error) {
	r, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	resp, err := c.Do(r)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxReply))
	return resp.StatusCode, b, err
}

func message(b []byte, code int) string {
	var e api.Error
	if json.Unmarshal(b, &e) == nil && e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("the other host replied %d", code)
}

// find looks a host up by its name or ID as a node.
func (l *links) find(node string) (h linkedHost, self bool, err error) {
	if node == l.d.node || node == l.id() {
		return linkedHost{}, true, nil
	}
	for _, h := range l.known() {
		if node == h.Name || node == h.ID {
			return h, false, nil
		}
	}
	return linkedHost{}, false, badf("no node called %q; see: agentctl nodes", node)
}

// forward passes a call on to the host that owns the agent.
func (l *links) forward(w http.ResponseWriter, r *http.Request, h linkedHost, path string) {
	if err := l.refuses(h.ID, h.Name); err != nil {
		reply(w, nil, err)
		return
	}
	if wantsTerminal(r) {
		l.relay(w, r, h, path)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		reply(w, nil, badf("bad request: %v", err))
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 100*time.Second)
	defer cancel()
	code, b, err := l.send(ctx, h, r.Method, path, body)
	if err != nil {
		_, fresh := l.d.found.get(h.ID)
		var op *net.OpError
		st := trouble(err, fresh)
		switch {
		case st == "not linked":
			err = fmt.Errorf("%s is no longer linked with this host", h.Name)
		case errors.As(err, &op) && op.Op == "dial":
			err = fmt.Errorf("%s cannot be reached, so nothing was changed", h.Name)
		default:
			err = fmt.Errorf("lost contact with %s; check the agent's state before trying again", h.Name)
		}
		status(w, http.StatusBadGateway, err)
		return
	}
	if err := l.unknownCall(h, code); err != nil {
		reply(w, nil, err)
		return
	}
	if r.Method != "GET" && code == http.StatusOK {
		l.check(ctx, h) // so that the next listing shows the change
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	w.Write(b)
}

// oldPaths lets hosts and website tabs that still say /v1/hosts instead of
// /v1/nodes carry on.
func oldPaths(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const was, is = "/v1/hosts", "/v1/nodes"
		if rest, ok := strings.CutPrefix(r.URL.Path, was); ok && (rest == "" || rest[0] == '/') {
			u := *r.URL
			u.Path = is + rest
			if u.RawPath != "" {
				u.RawPath = is + strings.TrimPrefix(u.RawPath, was)
			}
			r = r.Clone(r.Context())
			r.URL = &u
		}
		next.ServeHTTP(w, r)
	})
}

// clusterHandler adds the other nodes to the API for this host's own agents.
func (d *Daemon) clusterHandler() http.Handler {
	own := d.Handler()
	m := http.NewServeMux()
	m.Handle("/", own)
	m.HandleFunc("GET /v1/nodes", func(w http.ResponseWriter, r *http.Request) {
		reply(w, d.found.Nodes(time.Now()), nil)
	})
	m.HandleFunc("GET /v1/all", func(w http.ResponseWriter, r *http.Request) {
		reply(w, d.All(r.Context()), nil)
	})
	for _, x := range nodeCalls {
		method, sub := x[0], x[1]
		m.HandleFunc(method+" /v1/nodes/{node}"+sub, func(w http.ResponseWriter, r *http.Request) {
			h, self, err := d.links.find(r.PathValue("node"))
			image := r.PathValue("image")
			if err == nil && image != "" && !nameOK(image) {
				err = badf("no image called %q", image)
			}
			if err != nil {
				reply(w, nil, err)
				return
			}
			path := "/v1" + strings.Replace(sub, "{image}", image, 1)
			if !self {
				d.links.forward(w, r, h, path)
				return
			}
			r = r.Clone(r.Context())
			r.URL = &url.URL{Path: path}
			own.ServeHTTP(w, r)
		})
	}
	for _, x := range peerCalls {
		method, sub := x[0], x[1]
		m.HandleFunc(method+" /v1/nodes/{node}/agents/{name}"+sub, func(w http.ResponseWriter, r *http.Request) {
			h, self, err := d.links.find(r.PathValue("node"))
			if err != nil {
				reply(w, nil, err)
				return
			}
			if name := r.PathValue("name"); !nameOK(name) {
				reply(w, nil, badf("no agent called %q", name))
				return
			}
			path := "/v1/agents/" + url.PathEscape(r.PathValue("name")) + sub
			if !self {
				d.links.forward(w, r, h, path)
				return
			}
			r = r.Clone(r.Context())
			r.URL = &url.URL{Path: path}
			own.ServeHTTP(w, r)
		})
	}
	return d.clusters.route(m, false)
}

// nodeCalls is what linked hosts may ask about a node itself. Recipes are not
// changed this way: that is done on one host and spreads.
var nodeCalls = [][2]string{
	{"GET", "/doctor"}, {"GET", "/repos"}, {"GET", "/images"}, {"GET", "/images/{image}"},
	{"POST", "/images/{image}/build"}, {"GET", "/images/{image}/log"},
	{"GET", "/events"}, {"GET", "/work"},
}

// peerCalls is what linked hosts may ask of each other. Commands to run in a
// terminal are left out: a host never runs a command line from another one. For
// "/terminal" the host with the agent makes the command itself; see terminal.go.
var peerCalls = [][2]string{
	{"GET", ""}, {"DELETE", ""}, {"PUT", "/state"}, {"POST", "/restart"}, {"PUT", "/limits"}, {"GET", "/logs"},
	{"GET", "/purge"}, {"POST", "/purge"}, {"GET", "/sessions"}, {"PUT", "/session"}, {"POST", "/input"}, {"PUT", "/image"},
	{"POST", "/create"}, {"GET", "/signin"}, {"POST", "/signin"}, {"DELETE", "/signin"}, {"POST", "/signin/code"},
	{"POST", "/move"}, {"GET", "/move"}, {"POST", "/job"}, {"GET", "/job"}, {"POST", "/message"},
	{"POST", "/terminal"},
}

// moveCalls are what the host that an agent leaves asks of the one it goes to.
var moveCalls = [][2]string{{"POST", "/expect"}, {"POST", "/receive"}}

// peerHandler serves linked hosts.
func (l *links) peerHandler() http.Handler {
	own := l.d.Handler()
	m := http.NewServeMux()
	agentCalls := slices.Concat(peerCalls, moveCalls)
	for _, x := range agentCalls {
		m.Handle(x[0]+" /v1/agents/{name}"+x[1], own)
	}
	m.HandleFunc("POST /v1/peer/check", func(w http.ResponseWriter, r *http.Request) {
		// Unknown fields are fine: the other host may run a newer version.
		var q checkMessage
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&q); err != nil {
			reply(w, nil, badf("bad request: %v", err))
			return
		}
		a, err := l.authority()
		if err != nil {
			reply(w, nil, err)
			return
		}
		ip, _, _ := net.SplitHostPort(r.RemoteAddr)
		ip, _, _ = strings.Cut(ip, "%")
		l.learn(a.pem, linkedHost{ID: peerID(r), Name: q.Host.Name, Addr: ip, Port: q.Host.Port})
		if !compatible(l.version, q.Version) {
			reply(w, checkMessage{Host: linkedHost{ID: l.id(), Name: l.d.node, Port: l.d.web.httpsPort()}, Version: l.version}, nil)
			return
		}
		l.hint(q.Others)
		if err := l.d.web.adopt(q.Password, false); err != nil {
			log.Printf("password from %s: %v", q.Host.Name, err)
		}
		if err := l.d.notify.adopt(q.Notify, false); err != nil {
			log.Printf("notification settings from %s: %v", q.Host.Name, err)
		}
		out := l.greeting()
		out.MemoryMB, out.CPUs, out.Rev, out.Metrics = l.d.hostMB, l.d.hostCPUs, time.Now().UnixNano(), l.d.sampler.metrics()
		ctx, cancel := context.WithTimeout(r.Context(), checkTimeout-time.Second)
		defer cancel()
		var both sync.WaitGroup
		both.Go(func() { out.Clusters = l.d.clusters.shared(ctx) })
		if out.Agents, err = l.d.List(ctx); err != nil {
			out.Error = err.Error()
		}
		both.Wait()
		reply(w, out, nil)
	})
	for _, x := range nodeCalls {
		m.Handle(x[0]+" /v1"+x[1], own)
	}
	// The same calls for clusters that this host manages.
	theirs := l.d.clusters.route(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, badf("%s has no such cluster", l.d.node))
	}), true)
	for _, x := range agentCalls {
		m.Handle(x[0]+" /v1/nodes/{node}/agents/{name}"+x[1], theirs)
	}
	for _, x := range append(slices.Clone(nodeCalls), [2]string{"GET", "/origin"}) {
		m.Handle(x[0]+" /v1/nodes/{node}"+x[1], theirs)
	}
	m.HandleFunc("GET /v1/peer/recipes/{image}", func(w http.ResponseWriter, r *http.Request) {
		x, ok := l.d.recipes.get(r.PathValue("image"))
		if !ok && x.Version == 0 { // a deleted one is sent too
			reply(w, nil, badf("no such recipe"))
			return
		}
		reply(w, x, nil)
	})
	m.HandleFunc("POST /v1/peer/leave", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, l.drop(peerID(r)))
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !l.proved(r) {
			w.Header().Set("Connection", "close")
			status(w, http.StatusForbidden, errNotLinked)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/v1/peer/") {
			if err := l.refuses(peerID(r), "that host"); err != nil {
				reply(w, nil, err)
				return
			}
		}
		m.ServeHTTP(w, r)
	})
}

// proved reports whether the caller proved with its certificate that it is linked.
// The key is looked up again, since connections can outlive the one they were made with.
func (l *links) proved(r *http.Request) bool {
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 {
		return false
	}
	chain := r.TLS.VerifiedChains[0]
	a, err := l.authority()
	return err == nil && l.active() && chain[len(chain)-1].Equal(a.cert) && peerID(r) != ""
}

// peerID is the caller's host ID, as proved by its certificate.
func peerID(r *http.Request) string {
	for _, n := range r.TLS.PeerCertificates[0].DNSNames {
		if id, ok := strings.CutSuffix(n, peerDomain); ok && len(id) == 32 {
			return id
		}
	}
	return ""
}
