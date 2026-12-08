// Package e2e holds the end-to-end tests: the dcctl packages against a real Consul, and
// dcctl itself, built for linux and run in containers next to Consul, Patroni, Nomad and
// the arbiter, driven through its API. They need Docker and run on a developer machine
// only: they are skipped with -short, as in CI, and when Docker is not available, and
// run with make test when Docker is up.
//
// Every container and network of the tests carries the label dcctl-e2e and a name that
// starts with dcctl-e2e-, and publishes its ports on 127.0.0.1 only. Ryuk, the
// testcontainers reaper, is off unless TESTCONTAINERS_RYUK_DISABLED says otherwise: it
// publishes its port on every interface, and anyone who reaches it can have containers
// removed by label. Remove what a killed run leaves with
//
//	docker rm -f $(docker ps -aq -f label=dcctl-e2e); docker network rm $(docker network ls -q -f label=dcctl-e2e)
package e2e
