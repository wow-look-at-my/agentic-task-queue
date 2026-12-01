# syntax=docker/dockerfile:1
# The default agent image of agentic-task-queue: the slh coding agent, git and common build tools.
# The daemon copies its own binary into each container, so the image needs no part of the queue.
FROM debian:bookworm-slim

RUN apt-get update \
	&& apt-get install -y --no-install-recommends ca-certificates curl git build-essential jq ripgrep less procps \
	&& rm -rf /var/lib/apt/lists/*

# slh is a private package, so the build needs a read token as a secret.
# The same layer removes the files that hold the token, and the image keeps no copy of it.
RUN --mount=type=secret,id=buildhost_token,env=BUILDHOST_TOKEN,required=true \
	curl -fsSL -H "Authorization: Bearer $BUILDHOST_TOKEN" -o /tmp/install.sh https://apt.pazer.build/simple-llm-harness/slh/install.sh \
	&& sh /tmp/install.sh \
	&& apt-get install -y --no-install-recommends simple-llm-harness-slh \
	&& ln -s /usr/bin/simple-llm-harness-slh /usr/local/bin/slh \
	&& rm -f /tmp/install.sh /etc/apt/auth.conf.d/buildhost-private.conf /etc/apt/sources.list.d/buildhost-private.list \
	&& rm -rf /var/lib/apt/lists/*

# The agent runs as an ordinary user. The shim makes the checkout under /work.
RUN useradd --create-home --uid 1000 agent \
	&& mkdir /work \
	&& chown agent:agent /work
USER agent
WORKDIR /work
