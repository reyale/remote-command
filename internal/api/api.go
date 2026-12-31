// Package api holds the types and client shared by the command line and daemon.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	AuthAccount = "account"
	AuthAPIKey  = "apikey"
)

// Agent is an agent's settings plus its live state.
type Agent struct {
	Node          string  `json:"node"`
	Name          string  `json:"name"`
	Type          string  `json:"type"`
	Auth          string  `json:"auth"`
	Dir           string  `json:"dir"`
	Image         string  `json:"image"`
	MemoryMB      int64   `json:"memory_mb"`
	CPUs          float64 `json:"cpus"`
	On            bool    `json:"on"`
	State         string  `json:"state"`
	RemoteControl bool    `json:"remote_control"`
	Activity      string  `json:"activity,omitempty"` // while running, if the agent reports it
	Note          string  `json:"note,omitempty"`     // why it does not start
	Building      bool    `json:"building,omitempty"` // its image is being built
	Job           string  `json:"job,omitempty"`      // state of the job under way, if any
	UsedCPUs      float64 `json:"used_cpus,omitempty"`
	UsedMemoryMB  int64   `json:"used_memory_mb,omitempty"`
}

// What a running agent is doing.
const (
	ActivityReady   = "ready"
	ActivityWorking = "working"
	ActivityWaiting = "waiting for you"
	ActivityDone    = "done"
	ActivityError   = "stopped by an error"
)

// MoveRequest names where an agent goes, by api.Node.Target.
type MoveRequest struct {
	Target string `json:"target"`
	// Replace allows deleting an old copy of the agent there. It is the Check of
	// the Doomed that the owner was shown.
	Replace string `json:"replace,omitempty"`
	Keep    bool   `json:"keep,omitempty"` // leave the original behind, turned off
}

// MoveReply has the old copy that is in the way, if any. Then nothing was started.
type MoveReply struct {
	Old *Doomed `json:"old,omitempty"`
}

type MoveStatus struct {
	State    string `json:"state"` // "working", "done" or "failed"
	Message  string `json:"message"`
	To       string `json:"to"`
	CopiedMB int64  `json:"copied_mb"`
	TotalMB  int64  `json:"total_mb"`
}

// Work is something that takes a while: moving an agent, a one-off job, or
// building an image.
type Work struct {
	Kind     string    `json:"kind"`   // "move", "job" or "build"
	Target   string    `json:"target"` // Node.Target of where it happens
	Node     string    `json:"node"`
	Name     string    `json:"name"`  // of the agent or image
	State    string    `json:"state"` // "done", "failed", or anything else while under way
	Message  string    `json:"message,omitempty"`
	Text     string    `json:"text,omitempty"` // what the job is
	To       string    `json:"to,omitempty"`   // where an agent moves
	ToTarget string    `json:"to_target,omitempty"`
	DoneMB   int64     `json:"done_mb,omitempty"`
	TotalMB  int64     `json:"total_mb,omitempty"` // only while copying
	Started  time.Time `json:"started"`
	Ended    time.Time `json:"ended,omitzero"`
}

// Message is from one agent to another. Nothing says whether it will be answered.
type Message struct {
	ID   string    `json:"id"`
	From string    `json:"from"`         // NODE/NAME, set by the sender's daemon
	Re   string    `json:"re,omitempty"` // ID of the message that this answers
	Sent time.Time `json:"sent"`
	Text string    `json:"text"`
}

// InputRequest is text to type into an agent's terminal, or one key to press.
type InputRequest struct {
	Text string `json:"text,omitempty"`
	Key  string `json:"key,omitempty"` // enter, escape, up, down, 1 to 4
	// Unattended is for programs: the text is only typed if the agent has nothing
	// else to do and asks nothing, and the reply comes once it has begun.
	Unattended bool `json:"unattended,omitempty"`
}

// JobRequest is one piece of work: the agent is turned on for it, and off after.
type JobRequest struct {
	Text  string  `json:"text"`
	Fresh bool    `json:"fresh,omitempty"` // in a new conversation
	Hours float64 `json:"hours,omitempty"` // when to give up, 12 if not given
}

// States of a Job.
const (
	JobStarting = "starting"
	JobWorking  = "working"
	JobWaiting  = "waiting for you"
	JobDone     = "done"
	JobFailed   = "failed"
)

type Job struct {
	Text    string    `json:"text"`
	State   string    `json:"state"`
	Note    string    `json:"note,omitempty"`   // what went wrong
	Result  string    `json:"result,omitempty"` // the agent's last message
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended,omitzero"` // not there while under way
}

// TokenRequest makes a token for a program, such as a scheduler.
type TokenRequest struct {
	Name string `json:"name"`
}

type NewToken struct {
	Token string `json:"token"` // shown only once
}

type Token struct {
	Name string    `json:"name"`
	Made time.Time `json:"made"`
}

type InputReply struct {
	Entered bool `json:"entered"` // false if the text is typed but still needs Enter
}

// NotifySettings say where notifications go. The token is never sent back.
type NotifySettings struct {
	URL   string   `json:"url"` // server and topic, empty if off
	Token string   `json:"token,omitempty"`
	Skip  []string `json:"skip,omitempty"` // kinds of Event that are not sent; ignored when setting the address
}

// NotifyKinds are the kinds of Event.
var NotifyKinds = []string{"waiting", "done", "error", "crash", "job"}

// NotifySkip says which kinds of Event not to send to the phone.
type NotifySkip struct {
	Skip []string `json:"skip"`
}

// Event is something an agent's owner may want to know. Hosts keep their latest
// ones, also those that were not sent anywhere.
type Event struct {
	Time   time.Time `json:"time"`
	Target string    `json:"target"` // Node.Target of where the agent was
	Node   string    `json:"node"`
	Agent  string    `json:"agent"`
	Kind   string    `json:"kind"`
}

type AddRequest struct {
	Name     string  `json:"name"`
	Type     string  `json:"type"`
	Repo     string  `json:"repo,omitempty"`
	Dir      string  `json:"dir,omitempty"`
	Image    string  `json:"image,omitempty"`
	MemoryMB int64   `json:"memory_mb,omitempty"`
	CPUs     float64 `json:"cpus,omitempty"`
}

// ClusterRequest adds a Kubernetes cluster. Only the first two are required.
type ClusterRequest struct {
	Name         string `json:"name"`
	Kubeconfig   string `json:"kubeconfig,omitempty"`
	Context      string `json:"context,omitempty"`
	Namespace    string `json:"namespace,omitempty"`
	Registry     string `json:"registry,omitempty"`      // where this host sends images
	PullRegistry string `json:"pull_registry,omitempty"` // the same, as the cluster knows it
	PullSecret   string `json:"pull_secret,omitempty"`
	StorageGB    int    `json:"storage_gb,omitempty"`
}

type Cluster struct {
	Name         string `json:"name"`
	Status       string `json:"status"`
	Context      string `json:"context"`
	Namespace    string `json:"namespace"`
	Registry     string `json:"registry"`
	PullRegistry string `json:"pull_registry"`
	Found        bool   `json:"found"` // discovered on this host
}

// Origin is where a repository on this host was cloned from.
type Origin struct {
	Address  string `json:"address"`
	Unpushed int    `json:"unpushed"` // commits that are not there
}

// Recipe is a Dockerfile that adds to the standard image.
type Recipe struct {
	Text    string `json:"text"`
	Hash    string `json:"hash"`
	Version int64  `json:"version"`
	By      string `json:"by"` // host where it was last changed
}

type RecipeRequest struct {
	Text string `json:"text"`
	Was  string `json:"was"` // hash of the text that was edited, empty for a new recipe
}

// Image is a recipe's image on one host. The standard one is called "base".
type Image struct {
	Name   string     `json:"name"`
	State  string     `json:"state"`
	Note   string     `json:"note,omitempty"`
	Failed bool       `json:"failed,omitempty"` // the last build did
	Built  *time.Time `json:"built,omitempty"`
	SizeMB int64      `json:"size_mb"`
	Agents []string   `json:"agents"` // on this host
}

const (
	ImageReady    = "ready"
	ImageMissing  = "not built"
	ImageStale    = "out of date"
	ImageBuilding = "building"
)

type ImageRequest struct {
	Image string `json:"image"`
}

type BuildRequest struct {
	Force bool `json:"force,omitempty"`
}

type BuildReply struct {
	Started bool `json:"started"` // false if it is up to date
}

// CreateRequest adds an agent from the website.
type CreateRequest struct {
	Type  string `json:"type"`
	Repo  string `json:"repo"`
	Image string `json:"image,omitempty"`
}

type SignInRequest struct {
	Auth  string `json:"auth"`
	Key   string `json:"key,omitempty"`
	Trust bool   `json:"trust"` // the owner agrees that the agent trusts its repository
}

type SignInCode struct {
	Code string `json:"code"`
}

type SignInStatus struct {
	State   string `json:"state"` // "none", "working", "done" or "failed"
	URL     string `json:"url,omitempty"`
	Message string `json:"message,omitempty"`
}

type StateRequest struct {
	State string `json:"state"` // "on" or "off"
}

type LimitsRequest struct {
	MemoryMB int64   `json:"memory_mb,omitempty"`
	CPUs     float64 `json:"cpus,omitempty"`
}

type AuthRequest struct {
	Auth string `json:"auth"`
}

type PasswordRequest struct {
	Password string `json:"password"`
}

type WebStatus struct {
	On          bool     `json:"on"`
	URLs        []string `json:"urls,omitempty"`
	Fingerprint string   `json:"fingerprint,omitempty"` // of the root certificate
}

// Node is a place for agents: a host, or a Kubernetes cluster as a whole. A host
// may also be one only heard on the network. Until hosts are linked, all of it is
// what the other host claims.
type Node struct {
	ID       string    `json:"id"`
	Target   string    `json:"target,omitempty"` // what to give as MoveRequest.Target; the same on every host
	Name     string    `json:"name"`
	Address  string    `json:"address"`
	Port     int       `json:"port"` // HTTPS port, 0 if it has none
	Self     bool      `json:"self"`
	Linked   bool      `json:"linked"`
	Kind     string    `json:"kind,omitempty"` // "k8s" for a cluster
	Via      string    `json:"via,omitempty"`  // linked host that manages the cluster
	Status   string    `json:"status"`
	Degraded bool      `json:"degraded"` // low on disk
	LastSeen time.Time `json:"last_seen"`
	Metrics  *Metrics  `json:"metrics,omitempty"`
	Version  *Version  `json:"version,omitempty"`  // while online; not for clusters
	Outdated bool      `json:"outdated,omitempty"` // another linked host runs a newer one
}

// TerminalProtocol is the first protocol with which a host can show terminals.
const TerminalProtocol = 2

// Version is which agentctl a host runs.
type Version struct {
	Protocol int       `json:"protocol"` // how it talks with linked hosts; 0 for builds from before this was told
	Oldest   int       `json:"oldest"`   // the oldest protocol that it still works with
	Build    string    `json:"build,omitempty"`
	Time     time.Time `json:"time,omitzero"` // of the commit it was built from
}

// Metrics is how busy a node is.
type Metrics struct {
	CPUPercent   float64  `json:"cpu_percent"` // of all its CPUs together
	Load         float64  `json:"load"`        // over one minute
	MemoryMB     int64    `json:"memory_mb"`
	MemoryUsedMB int64    `json:"memory_used_mb"`
	DiskPercent  float64  `json:"disk_percent"`
	Conditions   []string `json:"conditions,omitempty"` // what is wrong, if anything
}

// Conditions, named as Kubernetes names those of its nodes. It has no CPUPressure.
const (
	DiskPressure   = "DiskPressure"
	MemoryPressure = "MemoryPressure"
	CPUPressure    = "CPUPressure"
	NodeNotReady   = "NodeNotReady" // clusters only
)

// NodeAgents is a node with its agents. For one that cannot be reached
// they are the last ones known.
type NodeAgents struct {
	Node
	MemoryMB int64     `json:"memory_mb"`
	CPUs     int       `json:"cpus"`
	Agents   []Agent   `json:"agents"`
	Updated  time.Time `json:"updated"`
	Error    string    `json:"error,omitempty"`
}

// LinkCode lets one more host join.
type LinkCode struct {
	Code    string    `json:"code"`
	Expires time.Time `json:"expires"`
}

type JoinRequest struct {
	Code string `json:"code"`
}

// Doomed is what purging an agent deletes besides its login and conversations.
type Doomed struct {
	Dir         string   `json:"dir"`
	DeletesDir  bool     `json:"deletes_dir"` // false for a shared folder
	Changes     int      `json:"changes"`     // files with uncommitted changes
	CommitCount int      `json:"commit_count"`
	Commits     []string `json:"commits,omitempty"`   // the first few that exist nowhere else
	Unchecked   string   `json:"unchecked,omitempty"` // why the folder could not be checked
	Check       string   `json:"check"`
}

type PurgeRequest struct {
	Check string `json:"check"`
}

// Session is one conversation of an agent.
type Session struct {
	ID      string    `json:"id"`
	Title   string    `json:"title"`
	Updated time.Time `json:"updated"`
	Current bool      `json:"current"`
}

type SessionRequest struct {
	ID string `json:"id"` // the start of a past one's ID, or empty for a new one
}

// Finding is one result of a health check. Fix is a command or empty.
type Finding struct {
	OK   bool   `json:"ok"`
	Text string `json:"text"`
	Fix  string `json:"fix,omitempty"`
}

type HostInfo struct {
	Name     string `json:"name"`
	MemoryMB int64  `json:"memory_mb"`
	CPUs     int    `json:"cpus"`
}

// Command is something the client runs itself because it needs the terminal.
type Command struct {
	State string   `json:"state"`
	Argv  []string `json:"argv,omitempty"`
}

type Error struct {
	Message string `json:"error"`
}

// Home is agentctl's state folder. AGENTCTL_HOME overrides it.
func Home() (string, error) {
	if h := os.Getenv("AGENTCTL_HOME"); h != "" {
		return filepath.Abs(h)
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(h, ".local", "share", "agentctl"), nil
}

func Socket(home string) string { return filepath.Join(home, "agentctl.sock") }

type Client struct{ http *http.Client }

func NewClient(socket string) *Client {
	return &Client{&http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}}
}

// AgentPath builds an API path for one agent, given as "name" or "node/name".
func AgentPath(name, sub string) string {
	p := "/v1/agents/"
	if node, n, ok := strings.Cut(name, "/"); ok {
		p, name = "/v1/nodes/"+url.PathEscape(node)+p[3:], n
	}
	p += url.PathEscape(name)
	if sub != "" {
		p += "/" + sub
	}
	return p
}

// Do sends in as JSON and decodes the reply into out. Either may be nil.
func (c *Client) Do(method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, "http://agentctl"+path, body)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			return errors.New("the agentctl daemon is not running; start it with: agentctl daemon install")
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var e Error
		if json.NewDecoder(resp.Body).Decode(&e) == nil && e.Message != "" {
			if strings.HasPrefix(e.Message, "no such API call") {
				return errors.New("the daemon still runs an older agentctl than this command; restart it with: systemctl --user restart agentctl")
			}
			return errors.New(e.Message)
		}
		return fmt.Errorf("daemon replied %s", resp.Status)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
