FROM ubuntu:24.04

RUN apt-get update \
    && apt-get install -y --no-install-recommends util-linux \
    && rm -rf /var/lib/apt/lists/*

ENTRYPOINT ["/usr/bin/nsenter", "--target", "1", "--mount", "--uts", "--ipc", "--net", "--pid", "--root", "--wd=/", "--", "/usr/local/lib/basewire/run-agent.sh"]
