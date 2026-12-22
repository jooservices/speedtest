# Speedtest staging image: the complete product (command center + agents) on Ubuntu.
# Binaries come from `make release` (dist/); the fleet engine is the pinned Ookla CLI, and the
# entrypoint migrates, bootstraps and supervises everything.
FROM ubuntu:24.04

# Ookla's official CLI (pinned, checksum verified) is the staging engine. Ubuntu's Python speedtest-cli stays
# available for standalone use only. It cannot substitute for Ookla on a fleet agent.
ARG OOKLA_VERSION="1.2.0"
ARG OOKLA_SHA256="5690596c54ff9bed63fa3732f818a05dbc2db19ad36ed68f21ca5f64d5cfeeb7"

# python3 (also pulled in by speedtest-cli) is listed explicitly because the entrypoint runs staging-endpoint.py.
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl tini postgresql-client jq procps tzdata python3 speedtest-cli \
 && rm -rf /var/lib/apt/lists/* \
 && speedtest-cli --version | head -1

ENV SPEEDTEST_OOKLA_BINARY=/usr/local/bin/speedtest
RUN if [ -n "$OOKLA_VERSION" ]; then \
      curl -fsSL -o /tmp/ookla.tgz "https://install.speedtest.net/app/cli/ookla-speedtest-${OOKLA_VERSION}-linux-x86_64.tgz" \
      && echo "${OOKLA_SHA256}  /tmp/ookla.tgz" | sha256sum -c - \
      && tar -xzf /tmp/ookla.tgz -C /usr/local/bin speedtest && rm -f /tmp/ookla.tgz \
      && version="$(/usr/local/bin/speedtest --version)" \
      && echo "$version" | grep -F "Speedtest by Ookla ${OOKLA_VERSION}."; \
    fi

RUN useradd --system --create-home --home-dir /var/lib/speedtest --shell /usr/sbin/nologin speedtest

COPY dist/speedtest-center-linux-amd64  /usr/local/bin/speedtest-center
COPY dist/speedtest-agent-linux-amd64   /usr/local/bin/speedtest-agent
COPY dist/speedtest-migrate-linux-amd64 /usr/local/bin/speedtest-migrate
COPY deploy/docker/entrypoint.sh        /usr/local/bin/entrypoint.sh
COPY deploy/docker/staging-endpoint.py  /usr/local/bin/staging-endpoint.py
COPY deploy/docker/node-entrypoint.sh   /usr/local/bin/node-entrypoint.sh
RUN chmod 0755 /usr/local/bin/speedtest-center /usr/local/bin/speedtest-agent /usr/local/bin/speedtest-migrate /usr/local/bin/entrypoint.sh /usr/local/bin/node-entrypoint.sh \
 && chmod 0644 /usr/local/bin/staging-endpoint.py

USER speedtest
WORKDIR /var/lib/speedtest
VOLUME ["/var/lib/speedtest"]
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/entrypoint.sh"]
