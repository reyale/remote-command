package daemon

import (
	"bytes"
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"embed"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

const (
	DefaultWebAddr = ":7443"

	cookieName   = "__Host-agentctl"
	sessionLife  = 30 * 24 * time.Hour
	hashRounds   = 600_000
	maxFailures  = 5
	failureReset = 15 * time.Minute
	minPassword  = 10
	maxPassword  = 200
)

//go:embed web
var webFiles embed.FS

// webPassword is shared by linked hosts. The higher version wins.
type webPassword struct {
	Salt    []byte `json:"salt"`
	Hash    []byte `json:"hash"` // empty when the site is off
	Rounds  int    `json:"rounds"`
	Version int64  `json:"version"`
}

// webState is saved to disk. It holds only hashes of the password and sessions.
type webState struct {
	webPassword
	Sessions map[string]time.Time `json:"sessions"` // token hash to expiry
}

// website is the HTTPS server, for browsers once a password is set and for
// other hosts once this one is linked.
type website struct {
	d    *Daemon
	addr string
	path string

	mu       sync.Mutex
	state    webState
	srv      *http.Server
	port     int
	failures map[string][]time.Time

	hashing sync.Mutex // one password check at a time, since each is slow on purpose
}

func openWebsite(d *Daemon) (*website, error) {
	w := &website{d: d, addr: d.cfg.WebAddr, path: filepath.Join(d.cfg.Home, "web.json"), failures: map[string][]time.Time{}}
	b, err := os.ReadFile(w.path)
	if err == nil {
		err = json.Unmarshal(b, &w.state)
	} else if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if err != nil {
		return nil, err
	}
	return w, nil
}

func (w *website) save() error { // the caller holds mu
	b, err := json.Marshal(w.state)
	if err != nil {
		return err
	}
	return writeFile(w.path, b)
}

// start opens the HTTPS port if anything needs it and it is not open yet.
func (w *website) start() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.srv != nil || (len(w.state.Hash) == 0 && !w.d.links.active()) {
		return nil
	}
	if _, err := w.d.links.authority(); err != nil {
		return err
	}
	l, err := net.Listen("tcp", w.addr)
	if err != nil {
		return err
	}
	w.port = l.Addr().(*net.TCPAddr).Port
	w.srv = &http.Server{
		Handler:           w.handler(),
		TLSConfig:         &tls.Config{GetCertificate: w.d.links.certificate, GetConfigForClient: w.d.links.serverConfig, MinVersion: tls.VersionTLS12},
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      2 * time.Minute, // stopping an agent can take a while
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          log.New(io.Discard, "", 0), // phones refusing the certificate, mostly
	}
	go func(s *http.Server) {
		if err := s.ServeTLS(privateOnly{l}, "", ""); !errors.Is(err, http.ErrServerClosed) {
			log.Printf("website: %v", err)
		}
	}(w.srv)
	log.Printf("HTTPS ready on port %d", w.port)
	return nil
}

// settle opens or closes the port to match what is needed now.
func (w *website) settle() error {
	w.mu.Lock()
	needed := len(w.state.Hash) > 0 || w.d.links.active()
	w.mu.Unlock()
	if needed {
		return w.start()
	}
	w.stop()
	return nil
}

func (w *website) password() webPassword {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state.webPassword
}

// adopt takes over a linked host's password if it is newer than ours. A host
// that is just joining always takes over the one it finds.
func (w *website) adopt(p webPassword, joining bool) error {
	if p.Version < 0 || len(p.Salt) > 64 || (len(p.Hash) != 0 && len(p.Hash) != 32) || p.Rounds < 0 || p.Rounds > 10*hashRounds {
		return errors.New("a linked host sent a damaged password record")
	}
	w.mu.Lock()
	cur := w.state.webPassword
	newer := p.Version > cur.Version || (p.Version == cur.Version && bytes.Compare(p.Hash, cur.Hash) > 0)
	if joining {
		newer = p.Version > 0 || len(p.Hash) > 0
	}
	if !newer {
		w.mu.Unlock()
		return nil
	}
	old := w.state
	w.state = webState{webPassword: p, Sessions: map[string]time.Time{}}
	err := w.save()
	if err != nil {
		w.state = old
	}
	w.mu.Unlock()
	if err != nil {
		return err
	}
	return w.settle()
}

func (w *website) stop() {
	w.mu.Lock()
	s := w.srv
	w.srv = nil
	w.mu.Unlock()
	if s != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if s.Shutdown(ctx) != nil {
			s.Close()
		}
	}
}

// privateOnly drops connections from public addresses, in case the port is ever
// exposed to the internet by mistake.
type privateOnly struct{ net.Listener }

func (p privateOnly) Accept() (net.Conn, error) {
	for {
		c, err := p.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if a, ok := c.RemoteAddr().(*net.TCPAddr); ok && isPrivate(a.IP) {
			return c, nil
		}
		c.Close()
	}
}

func hashPassword(pw string, salt []byte, rounds int) ([]byte, error) {
	return pbkdf2.Key(sha256.New, pw, salt, rounds, 32)
}

// SetPassword turns the site on and signs every browser out.
func (w *website) SetPassword(pw string) error {
	if len(pw) < minPassword || len(pw) > maxPassword {
		return badf("the password must be %d to %d characters long", minPassword, maxPassword)
	}
	salt := make([]byte, 16)
	rand.Read(salt)
	h, err := hashPassword(pw, salt, hashRounds)
	if err != nil {
		return err
	}
	w.mu.Lock()
	old := w.state
	w.state = webState{webPassword: webPassword{salt, h, hashRounds, old.Version + 1}, Sessions: map[string]time.Time{}}
	if err = w.save(); err != nil {
		w.state = old
	}
	w.mu.Unlock()
	if err != nil {
		return err
	}
	w.d.links.poke()
	return w.start()
}

// Off stops the site here and on linked hosts, and forgets the password.
func (w *website) Off() error {
	w.mu.Lock()
	old := w.state
	w.state = webState{webPassword: webPassword{Version: old.Version + 1}, Sessions: map[string]time.Time{}}
	err := w.save()
	if err != nil {
		w.state = old
	}
	w.mu.Unlock()
	if err != nil {
		return err
	}
	w.d.links.poke()
	return w.settle()
}

// httpsPort is 0 while the site is off.
func (w *website) httpsPort() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.srv == nil {
		return 0
	}
	return w.port
}

// reachable lists the IPv4 addresses other hosts can use for this one.
func (w *website) reachable() []net.IP {
	w.mu.Lock()
	defer w.mu.Unlock()
	if host, _, err := net.SplitHostPort(w.addr); err == nil {
		if ip := net.ParseIP(host); ip != nil && ip.To4() != nil && !ip.IsUnspecified() {
			return []net.IP{ip}
		}
	}
	var out []net.IP
	for _, ip := range hostIPs() {
		if ip.To4() != nil && !ip.IsLoopback() {
			out = append(out, ip)
		}
	}
	return out
}

func (w *website) Status() api.WebStatus {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := api.WebStatus{On: w.srv != nil && len(w.state.Hash) > 0}
	if !s.On {
		return s
	}
	if ca, err := w.d.links.authority(); err == nil {
		s.Fingerprint = ca.fingerprint()
	}
	port := ""
	if w.port != 443 {
		port = ":" + strconv.Itoa(w.port)
	}
	s.URLs = append(s.URLs, "https://"+w.d.node+".local"+port)
	for _, ip := range hostIPs() {
		if ip.To4() != nil && !ip.IsLoopback() {
			s.URLs = append(s.URLs, "https://"+ip.String()+port)
		}
	}
	return s
}

// link is the address of one of the website's pages, empty if the site is off.
func (w *website) link(page string) string {
	if s := w.Status(); s.On {
		return s.URLs[0] + "/#" + page
	}
	return ""
}

func tokenHash(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

func (w *website) signedIn(r *http.Request) bool {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	exp, ok := w.state.Sessions[tokenHash(c.Value)]
	return ok && time.Now().Before(exp)
}

// allow counts a sign-in attempt and reports whether this address may try. The
// attempt is counted before the slow check, so parallel guesses do not slip by.
func (w *website) allow(ip string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now()
	for k, v := range w.failures {
		if now.Sub(v[len(v)-1]) > failureReset {
			delete(w.failures, k)
		}
	}
	if len(w.failures[ip]) >= maxFailures {
		return false
	}
	w.failures[ip] = append(w.failures[ip], now)
	return true
}

var errTooMany = userError{"Too many attempts. Wait 15 minutes and try again."}

func (w *website) login(rw http.ResponseWriter, r *http.Request) {
	q, err := decode[api.PasswordRequest](r)
	if err != nil {
		reply(rw, nil, err)
		return
	}
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	if !w.allow(ip) {
		status(rw, http.StatusTooManyRequests, errTooMany)
		return
	}
	w.mu.Lock()
	st := w.state
	w.mu.Unlock()
	w.hashing.Lock()
	h, err := hashPassword(q.Password, st.Salt, max(st.Rounds, 1))
	w.hashing.Unlock()
	if err != nil || len(st.Hash) == 0 || subtle.ConstantTimeCompare(h, st.Hash) != 1 {
		status(rw, http.StatusUnauthorized, errors.New("Wrong password."))
		return
	}
	tok := rand.Text() + rand.Text()
	now := time.Now()
	w.mu.Lock()
	// The password may have changed during the slow check above.
	if subtle.ConstantTimeCompare(st.Hash, w.state.Hash) != 1 {
		w.mu.Unlock()
		status(rw, http.StatusUnauthorized, errors.New("The password was just changed. Try again."))
		return
	}
	delete(w.failures, ip)
	for k, exp := range w.state.Sessions {
		if now.After(exp) {
			delete(w.state.Sessions, k)
		}
	}
	w.state.Sessions[tokenHash(tok)] = now.Add(sessionLife)
	err = w.save()
	w.mu.Unlock()
	if err == nil {
		http.SetCookie(rw, &http.Cookie{Name: cookieName, Value: tok, Path: "/", MaxAge: int(sessionLife.Seconds()),
			Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	}
	reply(rw, nil, err)
}

func (w *website) logout(rw http.ResponseWriter, r *http.Request) {
	var err error
	if c, e := r.Cookie(cookieName); e == nil {
		w.mu.Lock()
		delete(w.state.Sessions, tokenHash(c.Value))
		err = w.save()
		w.mu.Unlock()
	}
	http.SetCookie(rw, &http.Cookie{Name: cookieName, Path: "/", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	reply(rw, nil, err)
}

// webCalls is the part of the API that the website may use. Sharing folders with
// agents and sending notifications to another address are left to the command
// line on purpose.
var webCalls = []string{
	"GET /v1/agents",
	"GET /v1/nodes",
	"PUT /v1/agents/{name}/state",
	"POST /v1/agents/{name}/restart",
	"PUT /v1/agents/{name}/limits",
	"GET /v1/agents/{name}/logs",
	"POST /v1/agents/{name}/input",
	"GET /v1/agents/{name}/sessions",
	"PUT /v1/agents/{name}/session",
	"GET /v1/all",
	"GET /v1/nodes/{node}/agents/{name}/sessions",
	"PUT /v1/nodes/{node}/agents/{name}/session",
	"PUT /v1/nodes/{node}/agents/{name}/state",
	"POST /v1/nodes/{node}/agents/{name}/restart",
	"PUT /v1/nodes/{node}/agents/{name}/limits",
	"GET /v1/nodes/{node}/agents/{name}/logs",
	"POST /v1/nodes/{node}/agents/{name}/input",
	"GET /v1/nodes/{node}/events",
	"GET /v1/nodes/{node}/work",
	"GET /v1/nodes/{node}/agents/{name}/job",
	"POST /v1/nodes/{node}/agents/{name}/job",
	"GET /v1/notify",
	"POST /v1/notify/on",
	"POST /v1/notify/test",
	"PUT /v1/notify/skip",
	"GET /v1/nodes/{node}/repos",
	"GET /v1/nodes/{node}/origin",
	"GET /v1/nodes/{node}/images",
	"GET /v1/nodes/{node}/images/{image}",
	"POST /v1/nodes/{node}/images/{image}/build",
	"GET /v1/nodes/{node}/images/{image}/log",
	"PUT /v1/nodes/{node}/agents/{name}/image",
	"POST /v1/nodes/{node}/agents/{name}/move",
	"GET /v1/nodes/{node}/agents/{name}/purge",
	"POST /v1/nodes/{node}/agents/{name}/purge",
	"POST /v1/nodes/{node}/agents/{name}/create",
	"GET /v1/nodes/{node}/agents/{name}/signin",
	"POST /v1/nodes/{node}/agents/{name}/signin",
	"DELETE /v1/nodes/{node}/agents/{name}/signin",
	"POST /v1/nodes/{node}/agents/{name}/signin/code",
}

func (w *website) handler() http.Handler {
	calls := w.d.clusterHandler()
	m := http.NewServeMux()
	private := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if !w.signedIn(r) {
				status(rw, http.StatusUnauthorized, errors.New("Sign in first."))
				return
			}
			h.ServeHTTP(rw, r)
		})
	}
	for _, p := range webCalls {
		m.Handle(p, private(calls))
	}
	m.Handle("GET /v1/host", private(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		reply(rw, api.HostInfo{Name: w.d.node, MemoryMB: w.d.hostMB, CPUs: w.d.hostCPUs}, nil)
	})))
	m.HandleFunc("POST /login", w.login)
	m.HandleFunc("POST /logout", w.logout)
	m.HandleFunc("GET /agentctl-root.crt", func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/x-x509-ca-cert")
		rw.Header().Set("Content-Disposition", `attachment; filename="agentctl-root.crt"`)
		if ca, err := w.d.links.authority(); err == nil {
			pem.Encode(rw, &pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw})
		}
	})
	files, err := fs.Sub(webFiles, "web")
	if err != nil {
		panic(err)
	}
	m.Handle("GET /", http.FileServerFS(files))

	guarded := http.NewCrossOriginProtection().Handler(m)
	peers, programs := w.d.links.peerHandler(), w.d.tokens.handler(calls)
	return oldPaths(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		// Only connections that asked for a linked host have verified chains.
		if len(r.TLS.VerifiedChains) > 0 {
			peers.ServeHTTP(rw, r)
			return
		}
		if r.Method == "POST" && r.URL.Path == joinPath {
			w.d.links.admit(rw, r)
			return
		}
		if len(w.password().Hash) == 0 {
			status(rw, http.StatusNotFound, errors.New("The website is off."))
			return
		}
		h := rw.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; form-action 'self'; base-uri 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		if r.Header.Get("Authorization") != "" { // a browser never adds this by itself
			programs.ServeHTTP(rw, r)
			return
		}
		guarded.ServeHTTP(rw, r)
	}))
}

func status(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(api.Error{Message: err.Error()})
}
