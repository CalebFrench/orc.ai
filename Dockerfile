FROM alpine:3

RUN --mount=type=cache,target=/etc/apk/cache \
  apk add --update npm go git

RUN npm install -g --ignore-scripts @earendil-works/pi-coding-agent

WORKDIR /work
ENTRYPOINT [ "pi" ]
