# PostgreSQL with Patroni from PGDG, as the patroni role installs them, and
# iptables, which cuts a datacenter off.
# postgres:17-trixie
FROM postgres@sha256:97fb53376be3e4fb1a8a61421daa69dcc3bf2fa39bda3259f5245f9a455af1a9

RUN apt-get update \
    && apt-get install -y --no-install-recommends 'patroni=4.1.*' python3-consul iptables \
    && rm -rf /var/lib/apt/lists/*

USER postgres
ENTRYPOINT ["patroni", "/etc/patroni/patroni.yml"]
