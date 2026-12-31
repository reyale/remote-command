# agentctl

Runs coding agents across a cluster of your own machines and Kubernetes clusters, and
manages them all as one. It does not depend on one vendor: Claude, Codex and Antigravity
(agy) run side by side, with the same commands and the same website.

- **One cluster, no central server.** Hosts find each other on the local network, and
  linking them takes one code. From then on any host can manage the agents on all of them.
- **Hosts and Kubernetes side by side.** A Kubernetes cluster is one more node for agents,
  next to your hosts.
- **Agents that last.** Each runs in a container of its own, comes back after a crash or
  reboot, and resumes its conversation.
- **Agents that move and talk.** An agent can move to another node with its conversation and
  files, and agents can message each other wherever they run.
- **Within reach.** Attach from a terminal, or use the website from your phone, and get a
  notification when an agent is done or needs an answer.

Not everything is built for every agent yet: see
[what works with which agent](#what-works-with-which-agent).

**How it is built:** [Architecture](#architecture) · [Security](#security)

**Using it:** [Install](#install) · [Use](#use) · [Images](#images) · [Kubernetes](#kubernetes) ·
[Moving an agent](#moving-an-agent) · [Website](#website) · [Notifications](#notifications) ·
[One-off jobs](#one-off-jobs) · [Messages between agents](#messages-between-agents) ·
[REST API](#rest-api-for-your-own-programs) · [Other hosts](#other-hosts) ·
[Tests](#tests)

## Architecture

Agents run on **nodes**, and a node is either a host or a whole Kubernetes cluster. **Hosts
and Kubernetes clusters are on the same level**: a cluster is not something inside a host,
but one more node next to it. What Kubernetes itself calls nodes, the machines inside a
cluster, agentctl leaves to Kubernetes. An agent on another node is
`NODE/NAME`, and `agentctl nodes` lists them all.

```mermaid
flowchart TB
  you[You: command line or website] --> magus & robo & k8s
  subgraph magus[magus: host]
    direction TB
    m1[magus/blog]
    m2[magus/shop]
  end
  subgraph robo[robo: host]
    direction TB
    r1[robo/docs]
  end
  subgraph k8s[k8s: Kubernetes cluster]
    direction TB
    k1[k8s/api]
    k2[k8s/tests]
  end
```

| | Host | Kubernetes cluster |
| --- | --- | --- |
| Agents are named | `magus/blog` | `k8s/blog` |
| Commands, website and REST API | the same | the same, but it cannot share a folder of yours (`--dir`) |
| An agent is | a Docker container | a StatefulSet with one pod |
| Its files are in | a Docker volume and a folder on the host | a volume in the cluster |
| Agents can move to | any other node | any other node |
| Managed by | its own daemon | the daemon of a host that can reach it, with `kubectl` |

The last row is the one real difference. No daemon runs in a cluster, so a host's
daemon speaks for it. If that host is off, the cluster's agents keep running but
cannot be managed.

### How it is connected

Every host runs one daemon, which owns the agents on that host and in the clusters that
it manages. There is no central server and no database: hosts that are linked talk to
each other directly, and any of them can be used to manage every node.

```mermaid
flowchart TB
  cli[agentctl<br>command line] -->|Unix socket| d1
  web[Website<br>on phone or computer] -->|HTTPS + password| d1
  prog[Your own programs<br>such as a cron job] -->|HTTPS + token| d1
  subgraph magus[Host magus]
    d1[agentctl daemon] -->|docker| a1[Agent<br>claude in tmux]
    d1 -->|docker| a2[Agent<br>codex in tmux]
  end
  subgraph robo[Host robo]
    d2[agentctl daemon] -->|docker| a3[Agent]
  end
  subgraph k8s[Kubernetes cluster]
    a4[Agent<br>pod + volume]
  end
  d1 <---->|HTTPS: commands| d2
  d1 <-...->|UDP: status| d2
  d1 ---->|kubectl| a4
  d1 ---->|push| ntfy[ntfy<br>on your phone]
```

### The parts

| Part | What it is |
| --- | --- |
| Daemon | One per host: a Go program, which is also the command line, run as a systemd user service. The only thing that changes agents |
| Agent | A container that runs one vendor CLI in tmux, with a home volume and a clone of a repository |
| Engine | How the daemon runs containers: the `docker` or the `kubectl` command. The rest of the daemon does not know which |
| Node | A host or a Kubernetes cluster, on the same level. Each has its own list of agents |
| Image | The standard image with git, tmux and the vendor CLIs, or a recipe that adds to it |

The code uses Go's standard library only. The website is plain HTML, CSS and JavaScript
inside the program.

### What works with which agent

To agentctl an agent is a command line program in a terminal, in a container. Most of it needs
to know no more than that. An agent's type only decides four things: how to start it, how to
sign in, how to resume its conversation, and how it reports what it is doing.

An API key is enough for all of it but the vendors' own phone apps, which need an account:

| | Claude | Codex | agy |
| --- | --- | --- | --- |
| Run on hosts and in Kubernetes, with limits and images | yes | yes | yes |
| Attach, and use its screen on the website | yes | yes | yes |
| Come back after a crash or reboot, and resume | yes | yes | yes |
| Notify you when it keeps crashing | yes | yes | yes |
| Use the vendor's phone app, with a vendor account | yes | not yet | yes |
| Add it from the website | yes | yes | with an API key |
| Show what it is doing, and notify you when it is done or asks | yes | yes | yes |
| One-off jobs | yes | yes | yes |
| Messages between agents | yes | yes | yes |
| Move to another node | yes | yes | yes |
| Switch between conversations | yes | yes | yes |

"Not yet" means not built, not ruled out. A type is added in the scripts in
`images/base` and the places in `internal/daemon` that check an agent's `Type`.

They report through different doors. Claude has hooks for all of it. Codex has hooks too, which
agentctl installs as managed settings, but none for a request that fails, so the daemon's
script also reads its window title. agy has hooks and a script that it runs whenever its state
changes. Before its first use, agy asks about its terms and about sharing your data with
Google. Those are yours to answer, in `agentctl setup` or on the website's Screen.

### One place for changes

The command line, the website, linked hosts and any program of yours all make the same
REST calls to a daemon. They differ in how they prove themselves and in what they may ask:

| Caller | Comes in by | Proves itself with | May do |
| --- | --- | --- | --- |
| Command line | Unix socket `agentctl.sock` | being your user on that host | everything |
| Website | HTTPS, port 7443 | password, then a cookie | a fixed list of calls (`webCalls`) |
| Your own programs, such as a nightly cron job | HTTPS, port 7443 | token | a shorter list (`tokenCalls`) |
| Linked hosts | HTTPS, port 7443 | certificate signed with the shared key | manage agents, read the host's state, build images |

Each agent has a lock, so two callers cannot change it at the same time. A call for an
agent elsewhere, `/v1/nodes/NODE/agents/NAME/...`, goes on to the daemon that owns it,
which takes the lock there:

```mermaid
sequenceDiagram
  participant P as Phone
  participant M as magus: daemon
  participant R as robo: daemon
  participant D as robo: Docker
  P->>M: PUT /v1/nodes/robo/agents/blog/state (cookie)
  M->>R: PUT /v1/agents/blog/state (certificate)
  R->>R: lock blog, save "on"
  R->>D: create or start the container
  R-->>M: done
  M-->>P: done
  R-)M: new status (multicast)
```

Attaching is the exception. To an agent of this host, the daemon only says which command to
run (`docker exec` or `kubectl exec` of `tmux attach`), and the command line runs it itself.
So a restart of the daemon does not end it.

To an agent of another host, the same kind of call is turned into an open connection for keys
and screen: from the command line to its own daemon, and on to the daemon with the agent,
which runs its own `tmux attach` in the container. If a daemon on the way stops, the
terminal closes and the agent carries on. Hosts with an older agentctl are reached over ssh
instead.

### Inside an agent

```
tini
└─ agent-start          keeps the tmux session; ends when the CLI does
   └─ tmux "main"
      └─ agent-run      picks the arguments: which conversation, remote control
         └─ claude | codex | agy
```

| In the container | From | Holds |
| --- | --- | --- |
| `/home/agent` | the agent's own Docker volume | login, conversations, current session ID, mailbox |
| the clone, at the same path as on the host | `~/agents/NAME` | the agent's work |
| `/run/agentctl` | the daemon's `activity/NAME` folder | what the agent is doing, and its calls to the daemon |

In a cluster the first two are on one volume, with the clone at `/work`, and the daemon
follows the third through `kubectl`.

- **Restarts.** The container is made with `--restart unless-stopped`, so Docker itself
  brings agents back after a crash or reboot, and they do not need the daemon to run.
  `agent-run` then resumes the saved conversation. The daemon stops an agent that
  restarts five times in ten minutes and marks it `failed`.
- **Activity.** The agent's hooks write one word, such as `working` or `done`, to
  `/run/agentctl/activity`. The daemon reads it once a second. Notifications, jobs, the
  colours on the website and the choice of when to announce a message all follow from it.
- **Scripts.** The daemon puts its own copy of these scripts into every container that it
  makes, so that they match its version without a new image.
- **Typing.** Prompts from the website, jobs and message notices are typed into tmux, as
  you would when attached.

### What is stored, and where

Docker or Kubernetes is always asked what is running. The daemon only stores what it
cannot ask, in `~/.local/share/agentctl`, readable by you alone:

| File | Holds |
| --- | --- |
| `agents.json` | each agent's type, folder, image and limits, and whether it should be on |
| `links.json` | linked hosts, and the shared root certificate **with its key** |
| `ca.pem`, `host-id` | this host's own root certificate and key, before linking; its random ID |
| `web.json`, `tokens.json` | hashes of the password, sessions and tokens |
| `notify.json`, `events.json` | the ntfy address and topic; the last 200 events |
| `jobs.json` | each agent's latest job, so that jobs go on after a restart of the daemon |
| `images/` | recipes |
| `clusters.json`, `clusters/NAME/` | known clusters, and the agents of each |

When it starts, the daemon compares `agents.json` with Docker. It makes containers that
are missing and stops those that should be off. If you stop or start one with `docker`
yourself, it shows that and leaves it while it runs. Progress of moves and image builds
is only in memory.

### Between hosts

Two channels, for two kinds of information:

| | Announcements | Commands |
| --- | --- | --- |
| How | UDP multicast, every 5 seconds and after a change | HTTPS, directly to one host |
| Carries | host name, ID, port and load; names, types, states and usage of agents | changes, logs, screens, terminals, settings, recipes, moves, messages |
| Protected | no: anyone on the network can read or fake it | encrypted, and both sides prove that they are linked |
| Used for | finding hosts and showing news at once | everything that matters |

- An announcement is a small binary message that starts with `AGCT`. It never grants
  anything. A host that hears a new one connects over HTTPS and checks the certificate,
  which names the host's ID.
- Linked hosts also check each other over HTTPS every 5 seconds. That brings the full list
  of agents, corrects anything faked, and keeps linking alive where multicast is blocked.
- The password, the notification settings and the recipes are the same on all linked
  hosts. They spread with those checks: each has a version, and the higher one wins. No
  host is in charge, so any may be asleep or off.

### Different versions

Hosts need not be updated at the same time. With every check they tell each other two things:
which build they run, and the number of the protocol they speak, with the oldest one they still
work with.

| If the other host | Then |
| --- | --- |
| runs another build of the same or a compatible protocol | all works. A host behind the newest one online is shown as "behind" in `agentctl nodes`, `agentctl doctor` and on the website, with its version. Nothing is blocked |
| lacks a call, since it is older | the call fails, nothing is changed, and you are told which host to update |
| speaks a protocol that is too old or too new | it is shown as `incompatible`. Neither sends the other commands or takes over its settings, until the older one is updated |

New versions add calls and fields and keep the old ones, so the last case is for changes that
cannot be made that way. Hosts from before this was told count as protocol 0. A cluster has no
version of its own, since its host's daemon does the work.

`agentctl version` shows the build of the command itself. To update a host, run the
[installer](#install) there again; its agents keep running.

### How images work

**Recipes are shared at once, images are made lazily.** A recipe is a few lines of text, so
every linked host that is online gets it within seconds. An image is over a gigabyte, so a node gets one only
when an agent there needs it. Saving a recipe builds nothing, and a node that never runs such
an agent never has the image.

```mermaid
flowchart LR
  need[An agent starts,<br>restarts or moves in] -->|image is<br>up to date| start[Start the agent]
  need -->|missing or<br>out of date| build[Host builds it<br>from the recipe]
  build -->|node is a host| start
  build -->|node is a<br>cluster| push[Host pushes it<br>to the registry]
  push --> pull[Kubernetes<br>pulls it] --> start
```

**What counts as out of date.** An image carries two labels: the hash of its recipe, and the ID
of the standard image it was built on. The host compares them each time, and builds if

- there is no image yet,
- the recipe has changed since, on this host or a linked one, or
- the standard image is newer, after `agentctl image update`.

So one edit reaches every node, but each rebuilds only at the next start or restart of an agent
that uses it. Agents that are running are never touched by a new recipe or image.

**While it builds.** An agent that is being restarted keeps running until the new image is there,
and one that moves keeps working where it was. If the build fails, the agent uses its older image
if there is one. A host builds one image at a time.

**The bridge to Kubernetes.** A cluster has no agentctl daemon, and its machines cannot see the
images in a host's Docker. A registry that both can reach joins the two:

```mermaid
flowchart LR
  subgraph host[Host that manages the cluster]
    recipe[Recipe] -->|docker build| image[Image<br>in Docker]
  end
  image -->|docker push,<br>missing layers only| reg[(Registry)]
  subgraph k8s[Kubernetes cluster]
    pod[Agent's pod]
  end
  reg -->|pull, by the<br>cluster's machines| pod
```

1. The host that manages the cluster does the work, with the same recipes and the same check as
   for its own agents. If it already has the image for itself, that one is used.
2. It pushes the image as `REGISTRY/agentctl:ID`, where ID comes from the image's content. A new
   build therefore gets a new name, and a pod never gets another image than the one meant for it.
   Docker sends only the layers that the registry lacks.
3. It names that image in the agent's StatefulSet, and Kubernetes pulls it.

The standard image goes the same way, the first time an agent in the cluster needs it. agentctl
finds the registry by itself if the cluster advertises one, as k3d does; otherwise you give it
with `--registry`. Host and cluster may know it by different addresses.

**What is not lazy or automatic**

- The standard image. Its Dockerfile is part of the program, and you build it on each host with
  `agentctl image update`.
- Cleaning up a registry. A host deletes images that a newer build replaced, once no agent uses
  them, but images in a registry stay until you delete them.

If a recipe is edited on two hosts that are out of contact, one edit wins and the other is kept
under a name such as `golang-laptop`.

### Features on top

- **Moves.** The two daemons agree first and the new host prepares the image, while the
  agent still works. Then it is stopped, and its home and clone go as one HTTPS request.
  Both sides count files and bytes. The original is marked as removed before the new one
  starts, so the two never run together, and is deleted once the new one runs.
- **Jobs.** The daemon looks at each job once a second: turn the agent on, wait for `ready`,
  type the text, wait for `done`, turn it off.
- **Messages.** `agent-msg` leaves a file in `/run/agentctl/out`. The daemon delivers it to the
  mailbox in the other agent's home, through that agent's host if needed, and puts the
  result in `/run/agentctl/in`. The sender's name comes from the daemon, not from the agent.
- **Kubernetes.** The daemon runs `kubectl` on the host, and nothing of agentctl's is
  installed in the cluster apart from the agents. An agent that is off has no pod. Signing
  in and looking at its files then use a short-lived tool pod on its volume.
- **Load figures** come from `/proc` and the containers' cgroups, read every 5 seconds.

### Where to look in the code

| Path | |
| --- | --- |
| `install.sh`, `cmd/agentctl/install.go` | building and installing agentctl, with the checks before it |
| `cmd/agentctl` | the command line |
| `internal/api` | the types and client that both sides share |
| `internal/daemon/server.go`, `daemon.go`, `store.go` | the API, an agent's life, what is saved |
| `internal/daemon/engine.go`, `docker.go`, `kube.go` | Docker and Kubernetes |
| `internal/daemon/discovery.go`, `status.go`, `links.go`, `version.go` | announcements, linking, passing calls on, versions |
| `internal/daemon/web.go`, `web/`, `tokens.go`, `cert.go` | the website, tokens and certificates |
| `internal/daemon/cluster.go`, `scout.go` | managing and finding clusters |
| `internal/daemon/images.go`, `recipes.go` | building images, sharing recipes |
| `internal/daemon/move.go`, `jobs.go`, `messages.go`, `activity.go`, `notify.go` | the features above |
| `images/base` | the standard image, and the scripts inside every agent |

## Security

agentctl is for **one person's own machines on a home network**. It is not built for several
users who should be kept apart, or for a site on the public internet.

**The idea: do not rely on an agent behaving well.** An agent runs commands, and it reads web
pages, issues and code that others wrote, which can talk it into things. So the question is not
whether it can be tricked, but what it can reach when it is. Five rules follow from that:

1. **Agents are contained, you are trusted.** The line that matters runs around each agent,
   not between you and your own hosts.
2. **An agent gets what its work needs, and nothing of yours besides.** It has its own login
   and its own clone of one repository. Your home folder, ssh keys and git credentials stay out.
3. **You are the way out.** An agent commits, and you review and push. agentctl never
   turns off an agent's own approval prompts, and it starts each in the mode that asks. For
   Codex that is a managed setting, which neither the agent nor a repository can change.
   The one command it allows without asking is `agent-msg`, for messages between agents.
4. **Each way in can do only what it is for.** A cron job's token can start work but not
   delete an agent. The website can do more, but not share your folders.
5. **Say what is not protected.** The gaps are listed below, so that you can decide.

### Who is trusted with what

| Who | Can | Cannot |
| --- | --- | --- |
| You, on the command line | everything. The daemon's socket is open to your user only | |
| A linked host | manage all agents and open their terminals, read the host's state, build images, link more hosts, change what linked hosts share: recipes, the website password, notifications | share a folder, or open a shell on the host |
| The website | manage agents, type to them and answer their prompts, delete them | share a folder, write recipes, change where notifications go |
| A token | see agents, turn them on and off, give them work, read a job's result | answer prompts, press keys, add, move or delete agents |
| An agent | say what it is doing, list and message other agents | give the daemon commands, or claim to be another agent |
| Others on the network | see the names and states of agents, and fake them for a moment | change anything |

### How an agent is contained

- **The container.** It does not run as root, has no Linux capabilities and cannot gain any,
  and does not get the Docker socket. In a cluster, pods meet the "restricted" security standard
  and have no access to the cluster's API.
- **Its share of the machine.** Memory, CPUs and the number of processes are limited, by default
  to half the host's memory and CPUs, so that a runaway agent does not take the host down.
- **Its files.** It sees its own home and its own clone. Only `--dir` changes that: the agent
  then works in your real folder, so use it for folders that you would let it change.
- **What it tells the daemon** is treated as input from a stranger: it is checked, it cannot
  point the daemon at other files, and the daemon itself fills in who sent a message.
- **Messages between agents** carry no authority. What one leads an agent to do needs the
  same approval as anything else.

### How the connections are protected

- **Between hosts:** TLS 1.3, with certificates on both sides from a key that only linked hosts
  have. Linking takes a code that works once, for 15 minutes.
- **Terminals from other hosts** end inside the agent's container. The caller names an agent
  and nothing else; the host with the agent makes the command itself and runs it without a
  shell, so whatever is typed is typed in the container. Only linked hosts get one, not
  the website or a token. Each is logged with the host it came from, and closes within
  seconds if the link is taken away (`new-key`, or `leave`).
- **Website:** HTTPS only, and connections from public addresses are dropped. Five wrong
  passwords lead to a wait of 15 minutes. Passwords, sessions and tokens are stored as hashes.
- **Announcements** are neither encrypted nor signed. That is why they are only shown and
  never acted on.
- **Notifications** hold names and what happened, nothing from the conversation.

### What is not protected

- **An agent has internet access and can reach your local network.** One that is tricked can
  send its clone, or its own login, elsewhere. Keep secrets out of repositories that you give
  to agents, and use a separate network if other devices at home are a concern.
- **A container is not a virtual machine.** It shares the host's kernel, so a flaw there could
  let an agent out.
- **Linked hosts stand or fall together.** Whoever takes over one controls the agents on all of
  them. After losing one, run `agentctl hosts new-key` and link the others again.
- **The website's password is worth a lot.** Whoever has it can tell your agents what to do and
  approve what they ask.
- **Your user account is the outer wall.** Whoever can use it, or Docker, controls the host.
  Logins and conversations are not encrypted on disk, and in a cluster, anyone who can read
  the namespace's volumes can read them.
- **An agent's clone can be a trap.** Its git settings can make git run programs as you. Run
  git in your own copy and fetch from the clone, as under [Use](#use).
- **The vendors are outside of this.** What an agent reads goes to its vendor, and with remote
  control, whoever can sign in to that account can steer the agent.

## Install

```
curl -fsSL https://raw.githubusercontent.com/reyale/remote-command/main/install.sh | bash
```

Run the same command again to update. It works for your user and does not use sudo. To read it
first, clone the repository and run `./install.sh`; with `--check` it only looks whether
agentctl would work here.

It needs Linux with systemd, git, and Docker that you may use. It builds the program with your
Go, or in a container if you have none. Before it changes anything it checks:

| Check | If not |
| --- | --- |
| You are not root, and systemd runs services for you | stops |
| git is there, and Docker answers you | stops |
| There is disk space for the standard image, and its sources can be reached (only if it is not built yet) | stops |
| No move, job or image build is under way (when updating) | stops |
| Docker can limit memory and CPUs, and is of a tested kind | warns |
| Port 7443 is free and `~/.local/bin` is in your `PATH` | warns |

It names all problems at once, with what to do about each. Then it puts the program in
`~/.local/bin`, starts the daemon as a service of your user and waits until it answers. If a
new version does not start, the one from before is put back. A first installation also builds
the standard image, which takes some minutes. Agents keep running during an update.

The daemon should start at boot, before you log in. The installer turns that on if it may.
If not, it shows the command for it, `sudo loginctl enable-linger $USER`. Later, `agentctl
doctor` looks for problems on all your nodes.

## Use

```
agentctl add blog --type claude --repo ~/dev/blog   # signs in and turns it on
agentctl attach blog                       # leave with Ctrl-b, then d
agentctl ls
```

`add` gives the agent its own clone in `~/agents/blog`. `agentctl setup blog`
changes how it signs in later. Agents have no push
credentials, so fetch their commits from there, review them and push yourself.
Run git in your own copy, not in the agent's: an agent can change its clone's git
settings, and those can make git run programs as you.

How each kind of agent can sign in:

| Sign-in | Claude | Codex | agy |
| --- | --- | --- | --- |
| Vendor account, with remote control | yes | not built yet | yes |
| API key, no remote control | yes | yes | yes |

A new agy agent that you add on the website shows "waiting for you" until you have answered
its first questions: open Screen and use the keys below it (Enter for the colours, then ↓ and
→ to reach Done). It takes no messages before that.

To take an agent's work, add its clone as a remote once, then fetch and review:

```
git remote add blog ~/agents/blog          # or robo:agents/blog, over ssh
git fetch blog
git log -p ..blog/main
git merge blog/main
```

`agentctl remove blog` keeps the agent's login, conversations and clone, and
adding it again picks them up. `agentctl remove blog --purge` deletes them too,
after listing commits you have not fetched.

`agentctl doctor` checks every node for things that stop agents from
running unattended: start at boot, disk space, old images and crashed agents. It
also mentions hosts that sleep when idle, since their agents pause meanwhile.

Some agents can also switch between conversations
([which](#what-works-with-which-agent)):

```
agentctl new blog                          # start fresh, keep the old one
agentctl sessions blog                     # list them
agentctl resume blog 1a2b3c4d              # go back to one
```

Switching interrupts what the agent is doing. Its files are the same in every
conversation.

`agentctl ls` and the website show what each agent is doing, if it reports that: ready,
working, waiting for you, done, or stopped by an error.

`agentctl top` shows how busy each node and agent is, and how much of each node is
promised to agents. The figures are the kernel's own, from the places Prometheus's
node_exporter and cAdvisor read, and hosts put theirs in their announcements. A
host's condition is named as in Kubernetes: `DiskPressure` (under 5% free),
`MemoryPressure` (under 5% available, or work waited for memory for 10% of the last
minute) or `CPUPressure` (work waited for a CPU for half of it).

## Images

An agent's image holds its tools. There are two kinds:

- **The standard image**, called `base`: git, tmux, common tools and the Claude, Codex and agy
  CLIs. Every agent uses it unless you choose another.
- **Your own images**, for agents that need more. Each comes from a recipe: a Dockerfile that
  adds to the standard image.

```sh
agentctl image edit golang          # write a recipe in your editor; or --file FILE
agentctl set blog --image golang    # or: agentctl add blog --image golang ...
agentctl restart blog               # builds the image if needed, then starts the agent on it
```

A recipe starts from the standard image and ends as the user `agent`:

```dockerfile
FROM agentctl/base:latest
USER root
RUN apt-get update && apt-get install -y --no-install-recommends golang
USER agent
```

It cannot copy files from your machine. Keep passwords and keys out of it, since every linked
host gets it.

| To | |
| --- | --- |
| see what is built on which node, and who uses it | `agentctl image ls` |
| show or delete a recipe | `agentctl image show NAME`, `agentctl image rm NAME` |
| build now instead of at the next start | `agentctl image build NAME`, or `NODE/NAME` for another node |
| see the output of the last build | `agentctl image log NAME` |
| get new versions of the CLIs | `agentctl image update`, on each host |

The CLIs do not update themselves inside agents. After `image update`, each agent changes over
at its next restart, and images made from the standard one are rebuilt then. The website shows
the same list and can start builds, but not change recipes. They are also plain files in
`~/.local/share/agentctl/images`, which you can edit directly.

## Kubernetes

Agents can also run in a Kubernetes cluster. One that runs on a host with agentctl
shows up by itself, next to your hosts, on the website and on linked hosts too.

```sh
agentctl nodes                      # lists clusters as well
agentctl add k8s/blog --type claude --repo ~/dev/blog
agentctl attach k8s/blog            # and on, off, logs, set, sessions, remove ...
agentctl fetch k8s/blog             # in your own copy: brings in its commits
```

- **Found by itself:** clusters that k3d or k3s runs on the host, and those in
  `~/.kube/config` with an address on that machine. agentctl only reads from them until
  you add an agent. `agentctl cluster rm NAME` hides one, and
  `AGENTCTL_FIND_CLUSTERS=off` turns looking off.
- **Added by hand:** a cluster that runs elsewhere, or one that needs other settings:
  `agentctl cluster add NAME`, with `--kubeconfig`, `--context` or `--registry`.
  Without these it is the cluster that kubectl uses. For a cluster that was also found,
  your settings count.
- The host needs `kubectl`. Linked hosts reach the cluster through that host; if it is
  off, agents in the cluster keep running but cannot be managed.
- **Images** go through a registry. agentctl uses the one that the cluster advertises
  (the `local-registry-hosting` ConfigMap, as k3d makes), or `--registry ghcr.io/NAME`
  after a `docker login` there. If the registry is private, give the name of a secret
  in the namespace with `--pull-secret`. See [How images work](#how-images-work).
- **Code** is cloned from the repository's `origin`, by the host with its own git
  access, and copied into the agent's volume. No git credentials go into the cluster,
  and commits that are not pushed are left out.
- Each agent is a StatefulSet with one pod and one volume (`--storage`, 20 GB) for its
  login, conversations and clone. Pods meet the "restricted" security standard and get
  no access to the cluster's API. Anyone who may read that namespace's volumes or run
  commands in its pods can read an agent's login.
- Limits can change without a restart from Kubernetes 1.33 on.

To try it: `k3d cluster create test --registry-create test-registry`.

## Moving an agent

```sh
agentctl migrate blog robo          # to a linked host
agentctl migrate blog k8s           # to a cluster; back again: migrate k8s/blog magus
```

The website has a **Move** button for the same.

- Its login, conversations and folder go with it, also work that is not committed. It
  carries on with the conversation it had.
- It is off while its files are copied, directly between the two hosts and encrypted. If
  that fails, it is turned on again where it was.
- The original is deleted once all files are accounted for on the other side and the
  agent runs there. If it does not start, or the original's folder changed meanwhile, the
  original stays, turned off, and you are told. `--keep` always leaves it. Do not turn
  both on: they share a login.
- If there is an old copy where it goes, you are told what that has that the agent lacks,
  and can have it replaced.
- This works for agents with a clone of their own. An agent that shares one of
  your folders (`--dir`) stays where it is.

## Website

```
agentctl web password      # set a password, which turns the site on
agentctl web               # show its addresses and certificate fingerprint
agentctl web off
```

It has three pages, and opens with Health. Notifications lists what your agents finished, asked or ran into,
with a link to each agent, and chooses what is sent to your phone. Tapping a message
on the phone opens the agent too. Health shows how busy each node is and
which agents use the most; tap one to open its agents.

Moves, jobs and image builds that are under way are shown at the top of Agents, with how
far they are, and for an hour how they ended. An agent is blue while it
moves.

Agents lists the agents and can move them, by dragging one to another node
or with Move. It can also turn them on or off, restart them, change their
limits or image, and switch between an agent's conversations. Screen shows an
agent's terminal and lets you type into it and answer its prompts, so whoever has
the password can tell your agents what to do. Images shows what is built on each host,
with the recipes, and can start a build.

It can also add agents and sign them in. It only clones: a git
repository from the host's home folder, or one at an `https://` or `git@` address,
with that host's own git access. Remove deletes an agent for good, with its login,
conversations and clone, after showing what work exists nowhere else. Sharing a folder,
writing a recipe and signing agy in with an account need the command line, and so does `agentctl
remove NAME`, which keeps the data.

The site is HTTPS on port 7443 and refuses connections from public addresses.
Browsers warn about its certificate until you install the host's root
certificate, which the sign-in page links to. Compare its fingerprint with
`agentctl web` first. It can only vouch for private addresses and local names.

## Notifications

To hear from your agents on your phone, use [ntfy](https://ntfy.sh):

```
agentctl notify https://ntfy.sh            # makes up a secret topic; subscribe to it in the app
agentctl notify test
agentctl notify off
```

You get a message when a prompt goes unanswered for a few seconds, when work that
took over a minute is done, when an error ends it, and when any agent keeps
crashing. Messages hold the host's and agent's names, what happened and a link to
the agent on the website, nothing from the conversation. On ntfy.sh, anyone who knows the topic can read them. Your
own server works too: `agentctl notify https://ntfy.example.com/agents --token`.
The setting is shared with linked hosts.

## One-off jobs

```
agentctl job blog "Update the dependencies, run the tests and commit"
agentctl job blog                # how it goes, then the agent's last message
```

This turns an agent on, has it do one thing, and turns it off again. `--new` does it
in a fresh conversation, and `--wait` waits and prints the agent's last message, with an
error code if it failed. An agent that was on already stays on.

- If the agent asks you something, you are notified and the job waits. Answer from the
  website, or attach. The job goes on from there.
- After 12 hours, or `--hours`, it is given up and the agent turned off.
- To stop a job, turn the agent off. If you press Escape in its terminal instead, the job
  ends but the agent stays on, for you to take over.
- The agent's files stay as they are. Ask it to commit or push what you want to keep.

## Messages between agents

Agents can find and message each other, on any node. They are
told how when they start, so you can just say "ask the shop agent which port it uses".
Inside an agent:

```
agent-msg list                              # the agents, as NODE/NAME, and what they do
agent-msg send robo/shop "Which port?"      # prints the message's ID, or why it failed
agent-msg send --re ID magus/blog "8080"    # the same, as an answer to a message
agent-msg read ID                           # the text, the sender and what it answers
```

- A message goes straight into the other agent's mailbox, or `send` fails: the agent is
  off, its host is offline, or 100 messages are unread. Nothing is held or tried again,
  and nothing says whether an answer will come.
- Once the other agent is idle, one line typed into its terminal says that there is a
  message. It does not say what is in it.
- Sending and reading need no approval from you. Whatever a message leads an agent to do
  asks you as always.
- An agent can send 60 messages an hour. The mailbox is in its home, unencrypted, and
  moves with it. `journalctl --user -u agentctl` has who wrote to whom, not the text.
- Agents from before this feature need one `agentctl restart NAME`.

## REST API for your own programs

A program of yours can use the REST API of any host to reach the agents on all nodes.
The website must be on. Make a token on that host:

```
agentctl token add nightly       # prints it once; agentctl token rm nightly ends it
```

| Call, under `https://HOST.local:7443` | |
| --- | --- |
| `GET /v1/all` | every node with its agents; other hosts can lag a little |
| `GET /v1/nodes/NODE/agents/NAME` | one agent as it is now |
| `PUT /v1/nodes/NODE/agents/NAME/state` | `{"state":"on"}` or `{"state":"off"}` |
| `POST /v1/nodes/NODE/agents/NAME/restart` | |
| `POST /v1/nodes/NODE/agents/NAME/job` | `{"text":"Update the dependencies"}`: turn it on, have it do this, turn it off |
| `GET /v1/nodes/NODE/agents/NAME/job` | how that goes, and the agent's last message |
| `POST /v1/nodes/NODE/agents/NAME/input` | `{"text":"Update the dependencies"}` types this to an agent that is on |
| `GET /v1/nodes/NODE/events` | what its agents finished, asked or ran into |

NODE in a path is a host's or cluster's name. Paths with `/v1/hosts` also still work.
Send the token as `Authorization: Bearer TOKEN`. An error has
another status than 200 and says why in `error`.

```
curl https://magus.local:7443/agentctl-root.crt -k -o root.crt   # compare with agentctl web
curl --cacert root.crt -H "Authorization: Bearer $TOKEN" \
  -d '{"text":"Update the dependencies, run the tests and commit"}' \
  https://magus.local:7443/v1/nodes/magus/agents/blog/job
```

**Example: work every night.** agentctl has no scheduler of its own, but cron does. On a
host with agentctl the command line is enough, without a token. This line in `crontab -e`
wakes an agent at 2:00, also one on another node, and turns it off when it is done:

```
0 2 * * *  $HOME/.local/bin/agentctl job k8s/blog "Update the dependencies, run the tests and commit" --new
```

From a machine without agentctl, save the `curl` call as a script and have cron run that. In
the morning, `agentctl job k8s/blog` shows how it went. If notifications are on, your phone
tells you if it needs an answer or fails, and when it is done if that took over a minute.

A job is most often all you need; see "One-off jobs". It can also take `"fresh":true` and
`"hours":2`. It is over once it has an `ended`, and then its `state` is `done` or `failed`.

To do the steps yourself: turning an agent on returns before it is ready: ask for the agent until its `activity` is
`ready`. Work is only taken by an agent that is `ready`, `done` or `stopped by an
error`, and the call returns once it has begun. Then ask until `activity` is `done`,
`stopped by an error` or `waiting for you`.

A token cannot answer an agent's prompts, read its screen beyond the end of a job, or add, move or delete
agents. But it can tell them what to do, so keep it as safe as a password. A new website
password does not end it.

## Other hosts

`agentctl nodes` also lists machines on your local network that run agentctl but are not
linked. [Install](#install) it on each, then link two of them:

```
agentctl hosts link            # on one: prints a code, good for 15 minutes
agentctl hosts join CODE       # on the other
```

Then `agentctl ls` and the website show the agents of both, and commands take
`NODE/NAME`:

```
agentctl off robo/blog
agentctl attach robo/blog      # no ssh needed; only add and setup use your ssh login
```

- Commands, limits, logs and the website password go directly between the two
  hosts over HTTPS. Both sides prove that they hold the shared key.
- **Linked hosts fully control each other's agents**, and any of them can link
  more hosts.
- `agentctl hosts leave` unlinks the host it runs on. To shut out a machine that
  was lost or taken over, run `agentctl hosts new-key` on one host and link the
  others to it again. Phones then need the new root certificate.

Each daemon announces its name, HTTPS port and disk state every five seconds by
UDP multicast to 239.255.71.67, port 7444. Linked hosts also announce the names
and states of their agents. **These messages are not encrypted or signed**, so
others on the network can read or fake them; they are only used for display. If
a firewall is on, allow UDP 7444 and TCP 7443 from the local network. To turn
announcements off, set `AGENTCTL_DISCOVERY=off` for the daemon.

## Tests

```
go test ./...
agentctl image update && go test -tags docker ./internal/daemon
KUBECONFIG=... go test -tags kube -run InACluster ./internal/daemon   # needs a cluster
```

The second set runs real containers with stand-in CLIs and needs no login.
