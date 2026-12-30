# The standard image with stand-ins for the vendor CLIs, so tests need no login.
FROM agentctl/base:latest
USER root
COPY --chmod=755 fake-cli /opt/fake-cli
RUN for c in claude codex agy; do ln -sf /opt/fake-cli /usr/local/bin/$c; done
USER agent
