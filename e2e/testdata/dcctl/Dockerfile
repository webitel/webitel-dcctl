# Base of the webitel-dcctl containers; the binary and its config are put in
# when a container is created. socat publishes listen.http, which serve
# accepts on loopback only, on a port Docker can map; iptables cuts a
# datacenter off.
# alpine:3.22
FROM alpine@sha256:49340b346798875b5592e5d420241f2f9cfba5f47e62ebb1446a1b34734e898f

RUN apk add --no-cache socat iptables \
    && adduser -D -H -u 10001 webitel-svc \
    && install -d -o webitel-svc /var/lib/webitel/webitel-dcctl-arbiter

USER webitel-svc
