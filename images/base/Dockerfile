# agentctl standard image: git, tmux, common tools and the three vendor CLIs.
# CLIs live in /opt/cli, not in the agent's home, because the home is a volume
# that outlives the image and would otherwise hide CLI updates.
FROM debian:bookworm-slim AS tools
# Lets "agentctl image update" find and delete the images it replaces.
LABEL agentctl.image=base
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates curl git tmux less procps ripgrep jq xz-utils \
      openssh-client python3 bubblewrap tini locales \
 && rm -rf /var/lib/apt/lists/* \
 && sed -i 's/# en_US.UTF-8/en_US.UTF-8/' /etc/locale.gen && locale-gen
ENV LANG=en_US.UTF-8

# Each CLI is its own stage, so BuildKit builds them in parallel.
# Changing CLI_REFRESH re-downloads them; "agentctl image update" does that.
FROM tools AS claude
ARG CLI_REFRESH=0
RUN mkdir -p /opt/cli/claude && echo "refresh $CLI_REFRESH" \
 && curl -fsSL https://claude.ai/install.sh -o /tmp/i.sh && HOME=/opt/cli/claude bash /tmp/i.sh

FROM tools AS codex
ARG CLI_REFRESH=0
RUN mkdir -p /opt/cli/codex && echo "refresh $CLI_REFRESH" \
 && curl -fsSL https://chatgpt.com/codex/install.sh -o /tmp/i.sh \
 && HOME=/opt/cli/codex CODEX_NON_INTERACTIVE=true sh /tmp/i.sh

FROM tools AS agy
ARG CLI_REFRESH=0
RUN mkdir -p /opt/cli/agy && echo "refresh $CLI_REFRESH" \
 && curl -fsSL https://antigravity.google/cli/install.sh -o /tmp/i.sh && HOME=/opt/cli/agy bash /tmp/i.sh

FROM tools
ARG UID=1000
ARG GID=1000
RUN groupadd -g $GID agent && useradd -m -u $UID -g $GID -s /bin/bash agent
COPY --from=claude /opt/cli/claude /opt/cli/claude
COPY --from=codex /opt/cli/codex /opt/cli/codex
COPY --from=agy /opt/cli/agy /opt/cli/agy
RUN for c in claude codex agy; do ln -s /opt/cli/$c/.local/bin/$c /usr/local/bin/$c; done
COPY claude-settings.json tmux.conf /opt/agentctl/
COPY agent-start agent-run agent-setup agent-session-hook agent-activity-hook agent-msg /usr/local/bin/
# Not COPY --chmod, which Docker without the buildx plugin does not know.
RUN cd /usr/local/bin && chmod 755 agent-start agent-run agent-setup agent-session-hook agent-activity-hook agent-msg
ENV DISABLE_AUTOUPDATER=1 TERM=xterm-256color
USER agent
ENTRYPOINT ["tini", "--"]
CMD ["agent-start"]
