# Base of the webitel-dcctl containers; the binary and its config are copied
# in when a container is created. socat publishes listen.http, which serve
# accepts on loopback only, on a port Docker can map.
FROM alpine:3.22

RUN apk add --no-cache socat
