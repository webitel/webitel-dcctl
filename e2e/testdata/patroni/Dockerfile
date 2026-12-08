# PostgreSQL with Patroni from PGDG, as the patroni role installs them.
FROM postgres:17-trixie

RUN apt-get update \
    && apt-get install -y --no-install-recommends 'patroni=4.1.*' python3-consul \
    && rm -rf /var/lib/apt/lists/*

USER postgres
ENTRYPOINT ["patroni", "/etc/patroni/patroni.yml"]
