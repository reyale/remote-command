#!/bin/bash
# Installs or updates agentctl for the current user:
#
#   curl -fsSL https://raw.githubusercontent.com/reyale/remote-command/main/install.sh | bash
#
# or, from a copy of the repository: ./install.sh [--check]
#
# It builds the program, with Go in a container if there is none here. The rest is done
# by "agentctl install", which first checks the host and changes nothing if that fails.
set -euo pipefail

repo=https://github.com/reyale/remote-command.git
golang=golang:1.27
self=${BASH_SOURCE[0]:-}

# main is read whole before it runs, in case the download breaks off.
main() {
  local problems=() src= go tmp= fetched=
  [[ $(uname -s) == Linux ]] || problems+=("agentctl needs Linux.")
  [[ $(id -u) != 0 ]] || problems+=("Run this as the user who will own the agents, without sudo.")
  command -v git > /dev/null || problems+=("git is missing. Install it with your package manager.")
  go=$(find_go)
  if [[ -z $go ]]; then # then Docker has to build it
    if ! command -v docker > /dev/null; then
      problems+=("Docker is missing. See https://docs.docker.com/engine/install/")
    elif ! docker version > /dev/null 2>&1; then
      problems+=("Docker does not answer. Is it running, and may you use it (sudo usermod -aG docker \$USER, then log in again)?")
    fi
  fi
  if ((${#problems[@]})); then
    printf 'agentctl cannot be installed yet:\n' >&2
    printf '  !!  %s\n' "${problems[@]}" >&2
    exit 1
  fi

  if [[ -f $self && $self == *install.sh ]]; then
    src=$(cd "$(dirname "$self")" && pwd)
  fi
  # Piped into bash, it is no file, and the current folder has nothing to do with it.
  if [[ -z $src || ! -d $src/cmd/agentctl ]]; then
    tmp=$(mktemp -d)
    trap "rm -rf '$tmp'" EXIT
    src=$tmp/src
    echo "Downloading agentctl"
    git clone -q --depth 1 "$repo" "$src"
  fi
  mkdir -p "$src/bin"
  echo "Building agentctl"
  # Static, so that it does not matter where it was built.
  if [[ -z $go ]] || ! (cd "$src" && CGO_ENABLED=0 "$go" build -o bin/agentctl ./cmd/agentctl); then
    if ! docker image inspect "$golang" > /dev/null 2>&1; then
      echo "Getting Go, only to build this (about 300 MB)"
      docker pull -q "$golang" > /dev/null
      fetched=1
    fi
    docker run --rm --user "$(id -u):$(id -g)" -v "$src:/src" -w /src -e HOME=/tmp -e CGO_ENABLED=0 \
      "$golang" go build -o bin/agentctl ./cmd/agentctl
    [[ -z $fetched ]] || docker rmi "$golang" > /dev/null || true
  fi
  "$src/bin/agentctl" install "$@"
}

# find_go prints where Go is, if it is new enough to fetch the version it needs itself.
find_go() {
  local g v
  for g in "$(command -v go || true)" ~/.local/go/bin/go /usr/local/go/bin/go; do
    [[ -x $g ]] || continue
    v=$("$g" env GOVERSION 2> /dev/null) || continue
    [[ $v =~ ^go1\.([0-9]+) ]] && ((BASH_REMATCH[1] >= 21)) && { echo "$g"; return; }
  done
  return 0
}

main "$@"
