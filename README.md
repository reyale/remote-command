# agentctl

Runs Claude, Codex and Antigravity (agy) agents in Docker containers that
survive reboots, resume their conversation, and can be attached to from a
terminal. Agents signed in with a vendor account can also be used from that
vendor's phone app.

This is an early version.

## Install

Needs Linux with systemd, Docker (your user must be able to run `docker`), git
and Go 1.27 or newer.

```
go build -o ~/.local/bin/agentctl ./cmd/agentctl
agentctl image update                      # build the standard image
agentctl daemon install                    # run the daemon as a user service
sudo loginctl enable-linger $USER          # start it at boot without a login
```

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

`agentctl doctor` checks every linked host for things that stop agents from
running unattended: start at boot, disk space, old images and crashed agents. It
also mentions hosts that sleep when idle, since their agents pause meanwhile.

Claude agents can also switch between conversations:

```
agentctl new blog                          # start fresh, keep the old one
agentctl sessions blog                     # list them
agentctl resume blog 1a2b3c4d              # go back to one
```

Switching interrupts what the agent is doing. Its files are the same in every
conversation.

`agentctl ls` and the website show what each Claude agent is doing: ready,
working, waiting for you, done, or stopped by an error.

`agentctl top` shows how busy each host and agent is, and how much of each host is
promised to agents. The figures are the kernel's own, from the places Prometheus's
node_exporter and cAdvisor read, and hosts put theirs in their announcements. A
host's condition is named as in Kubernetes: `DiskPressure` (under 5% free),
`MemoryPressure` (under 5% available, or work waited for memory for 10% of the last
minute) or `CPUPressure` (work waited for a CPU for half of it).

To give agents more tools, write a recipe: a Dockerfile that adds to the standard
image.

```sh
agentctl image edit node            # opens your editor; or --file FILE
agentctl set blog --image node      # or: agentctl add blog --image node ...
agentctl restart blog
agentctl image ls                   # what is built where, and who uses it
```

Linked hosts keep the same recipes, sent over their encrypted connection. Images are
not sent: a host builds one when an agent there is turned on or restarted and the
image is missing, its recipe changed or the standard image is newer. Until that is
done a running agent keeps going, and if it fails the agent uses its older image. If
a recipe is edited on two hosts that are out of contact, one edit wins and the other
is kept under a name such as `node-laptop`. Recipes are also plain files in
`~/.local/share/agentctl/images`. Keep passwords and keys out of them.

## Kubernetes

Agents can also run in a Kubernetes cluster. One that runs on a host with agentctl
shows up by itself, next to your hosts, on the website and on linked hosts too.

```sh
agentctl hosts                      # lists clusters as well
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
  in the namespace with `--pull-secret`. The host builds an image if needed and sends
  what the registry does not have. agentctl does not delete old images there.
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
- This works for Claude agents with a clone of their own. An agent that shares one of
  your folders (`--dir`) stays where it is.

To hear about it on your phone, use [ntfy](https://ntfy.sh):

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

| Sign-in | Claude | Codex | agy |
| --- | --- | --- | --- |
| Vendor account, with remote control | yes | not built yet | yes |
| API key, terminal only | yes | yes | yes |

## Website

```
agentctl web password      # set a password, which turns the site on
agentctl web               # show its addresses and certificate fingerprint
agentctl web off
```

It has three pages, and opens with Health. Notifications lists what your agents finished, asked or ran into,
with a link to each agent, and chooses what is sent to your phone. Tapping a message
on the phone opens the agent too. Health shows how busy each host and cluster is and
which agents use the most; tap one to open its agents.

Moves, jobs and image builds that are under way are shown at the top of Agents, with how
far they are, and for an hour how they ended. An agent is blue while it
moves.

Agents lists the agents and can move them, by dragging one to another host or cluster
or with Move. It can also turn them on or off, restart them, change their
limits or image, and switch between a Claude agent's conversations. Screen shows an
agent's terminal and lets you type into it and answer its prompts, so whoever has
the password can tell your agents what to do. Images shows what is built on each host,
with the recipes, and can start a build.

It can also add Claude and Codex agents and sign them in. It only clones: a git
repository from the host's home folder, or one at an `https://` or `git@` address,
with that host's own git access. Remove deletes an agent for good, with its login,
conversations and clone, after showing what work exists nowhere else. Sharing a folder,
writing a recipe and adding agy agents need the command line, and so does `agentctl
remove NAME`, which keeps the data.

The site is HTTPS on port 7443 and refuses connections from public addresses.
Browsers warn about its certificate until you install the host's root
certificate, which the sign-in page links to. Compare its fingerprint with
`agentctl web` first. It can only vouch for private addresses and local names.

## One-off jobs

```
agentctl job blog "Update the dependencies, run the tests and push a branch"
agentctl job blog                # how it goes, then the agent's last message
```

This turns a Claude agent on, has it do one thing, and turns it off again. `--new` does it
in a fresh conversation, and `--wait` waits and prints the agent's last message, with an
error code if it failed. An agent that was on already stays on.

- If the agent asks you something, you are notified and the job waits. Answer from the
  website, or attach. The job goes on from there.
- After 12 hours, or `--hours`, it is given up and the agent turned off.
- To stop a job, turn the agent off. If you press Escape in its terminal instead, the job
  ends but the agent stays on, for you to take over.
- The agent's files stay as they are. Ask it to commit or push what you want to keep.

## Messages between agents

Claude agents can find and message each other, on any linked host or cluster. They are
told how when they start, so you can just say "ask the shop agent which port it uses".
Inside an agent:

```
agent-msg list                              # the agents, as HOST/NAME, and what they do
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

## For schedulers and other programs

agentctl has no scheduler. One can use the REST API of any host to reach the agents on
all linked hosts and clusters. The website must be on. Make a token on that host:

```
agentctl token add nightly       # prints it once; agentctl token rm nightly ends it
```

| Call, under `https://HOST.local:7443` | |
| --- | --- |
| `GET /v1/all` | every host and cluster with its agents; other hosts can lag a little |
| `GET /v1/hosts/HOST/agents/NAME` | one agent as it is now |
| `PUT /v1/hosts/HOST/agents/NAME/state` | `{"state":"on"}` or `{"state":"off"}` |
| `POST /v1/hosts/HOST/agents/NAME/restart` | |
| `POST /v1/hosts/HOST/agents/NAME/job` | `{"text":"Update the dependencies"}`: turn it on, have it do this, turn it off |
| `GET /v1/hosts/HOST/agents/NAME/job` | how that goes, and the agent's last message |
| `POST /v1/hosts/HOST/agents/NAME/input` | `{"text":"Update the dependencies"}` types this to an agent that is on |
| `GET /v1/hosts/HOST/events` | what its agents finished, asked or ran into |

HOST in a path is a host's or cluster's name. Send the token as `Authorization: Bearer
TOKEN`. An error has another status than 200 and says why in `error`.

```
curl https://magus.local:7443/agentctl-root.crt -k -o root.crt   # compare with agentctl web
curl --cacert root.crt -H "Authorization: Bearer $TOKEN" \
  -d '{"text":"Update the dependencies, run the tests and push a branch"}' \
  https://magus.local:7443/v1/hosts/magus/agents/blog/job
```

A job is most often all you need; see "One-off jobs". It can also take `"fresh":true` and
`"hours":2`. It is over once it has an `ended`, and then its `state` is `done` or `failed`.

To do the steps yourself: turning an agent on returns before it is ready: ask for the agent until its `activity` is
`ready`. Work is only taken by a Claude agent that is `ready`, `done` or `stopped by an
error`, and the call returns once it has begun. Then ask until `activity` is `done`,
`stopped by an error` or `waiting for you`.

A token cannot answer an agent's prompts, read its screen beyond the end of a job, or add, move or delete
agents. But it can tell them what to do, so keep it as safe as a password. A new website
password does not end it.

## Other hosts

`agentctl hosts` lists the machines running agentctl on your local network. To
link two of them:

```
agentctl hosts link            # on one: prints a code, good for 15 minutes
agentctl hosts join CODE       # on the other
```

Then `agentctl ls` and the website show the agents of both, and commands take
`HOST/NAME`:

```
agentctl off robo/blog
agentctl attach robo/blog      # attach, add and setup go over your ssh login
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

## How it works

- One daemon makes every change, one at a time per agent. The command line talks
  to it over a Unix socket that only you can open.
- Each agent is one container running its CLI in tmux. Docker restarts it after
  a crash or reboot; five restarts in ten minutes mark it `failed`.
- An agent's login, conversations and current session ID are in its own Docker
  volume. `remove` keeps that volume and the clone.
- Containers get no Linux capabilities, no Docker socket and no access to your
  home folder. They do have internet access.
- Limits default to half the host's memory and CPUs per agent.

Anyone who can use the daemon's socket or Docker effectively controls the host.

## Tests

```
go test ./...
agentctl image update && go test -tags docker ./internal/daemon
KUBECONFIG=... go test -tags kube -run InACluster ./internal/daemon   # needs a cluster
```

The second set runs real containers with stand-in CLIs and needs no login.
