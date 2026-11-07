FROM alpine:3

RUN --mount=type=cache,target=/etc/apk/cache \
  apk add --update npm go git

RUN npm install -g --ignore-scripts @earendil-works/pi-coding-agent

# pi keeps its agent directory under HOME, which the server sets to /tmp, and it writes there
# even with --no-session: a session directory, a trust lock, its debug log. Docker makes the
# parent of any bind target root-owned, so the image makes this one first and leaves it open
# to whoever the container runs as - the host's uid, not a fixed one.
RUN mkdir -p /tmp/.pi/agent && chmod 777 /tmp/.pi/agent

WORKDIR /work
ENTRYPOINT [ "pi" ]
