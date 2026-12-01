package patroni_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/webitel/webitel-dcctl/internal/source"
	"github.com/webitel/webitel-dcctl/internal/source/patroni"
)

func TestClient_mutations(t *testing.T) {
	p := newPKI(t)
	rec := &recorder{}
	addr := p.serve(t, rec.handler(http.StatusOK, `{"ttl":30}`))
	c := newClient(t, p, patroni.Options{Username: "patroni", Password: testPassword})
	ctx := t.Context()

	cfg, err := c.PatchConfig(ctx, addr, map[string]any{"standby_cluster": nil})
	require.NoError(t, err)
	assert.EqualValues(t, 30, cfg["ttl"])

	msg, err := c.Switchover(ctx, addr, "pg-1", "pg-2")
	require.NoError(t, err)
	assert.Equal(t, `{"ttl":30}`, msg, "the answer of Patroni is returned")

	_, err = c.Switchover(ctx, addr, "pg-1", "")
	require.NoError(t, err)
	_, err = c.Failover(ctx, addr, "pg-2")
	require.NoError(t, err)

	require.Len(t, rec.reqs, 4)

	want := []struct{ method, path, body string }{
		{http.MethodPatch, "/config", `{"standby_cluster":null}`},
		{http.MethodPost, "/switchover", `{"leader":"pg-1","candidate":"pg-2"}`},
		{http.MethodPost, "/switchover", `{"leader":"pg-1"}`},
		{http.MethodPost, "/failover", `{"candidate":"pg-2"}`},
	}

	for i, w := range want {
		got := rec.reqs[i]
		assert.Equal(t, w.method, got.method)
		assert.Equal(t, w.path, got.path)
		assert.JSONEq(t, w.body, got.body)
		assert.Equal(t, "application/json", got.contentType)
		assert.True(t, got.hasAuth, "%s %s must be authenticated", w.method, w.path)
		assert.Equal(t, "patroni", got.user)
		assert.Equal(t, testPassword, got.pass)
	}
}

func TestClient_mutations_requireArguments(t *testing.T) {
	p := newPKI(t)
	c := newClient(t, p, patroni.Options{})

	_, err := c.Switchover(t.Context(), "127.0.0.1:1", "", "pg-2")
	require.Error(t, err)

	_, err = c.Failover(t.Context(), "127.0.0.1:1", "")
	require.Error(t, err)
}

func TestClient_redirectIsNotFollowed(t *testing.T) {
	p := newPKI(t)
	rec := &recorder{}
	target := p.serve(t, rec.handler(http.StatusOK, `{}`))
	addr := p.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://"+target+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	c := newClient(t, p, patroni.Options{Username: "patroni", Password: testPassword})

	_, err := c.Failover(t.Context(), addr, "pg-2")
	require.Error(t, err)
	assertReason(t, err, source.ReasonHTTP)
	assert.Empty(t, rec.reqs, "credentials must not follow a redirect")
}

func TestClient_statusErrorKeepsPatroniMessage(t *testing.T) {
	p := newPKI(t)
	addr := p.serve(t, (&recorder{}).handler(http.StatusPreconditionFailed, "candidate name does not match with sync_standby"))
	c := newClient(t, p, patroni.Options{Username: "patroni", Password: testPassword})

	_, err := c.Switchover(t.Context(), addr, "pg-1", "pg-2")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "candidate name does not match")

	var se *source.StatusError
	require.ErrorAs(t, err, &se)
	assert.Equal(t, http.StatusPreconditionFailed, se.Code)
}

// calls returns every method of the client against addr.
func calls(t *testing.T, c *patroni.Client, addr string) map[string]func() error {
	t.Helper()

	return map[string]func() error{
		"State":      func() error { return drop(c.State(t.Context(), addr)) },
		"Cluster":    func() error { return drop(c.Cluster(t.Context(), addr)) },
		"Config":     func() error { return drop(c.Config(t.Context(), addr)) },
		"History":    func() error { return drop(c.History(t.Context(), addr)) },
		"Primary":    func() error { return drop(c.Primary(t.Context(), addr)) },
		"Patch":      func() error { return drop(c.PatchConfig(t.Context(), addr, map[string]any{"ttl": 1})) },
		"Switchover": func() error { return drop(c.Switchover(t.Context(), addr, "pg-1", "pg-2")) },
		"Failover":   func() error { return drop(c.Failover(t.Context(), addr, "pg-2")) },
	}
}

func drop[T any](_ T, err error) error { return err }

func requireClassified(t *testing.T, c *patroni.Client, addr string, only []string, want source.Reason) {
	t.Helper()

	all := calls(t, c, addr)

	for _, name := range only {
		err := all[name]()
		require.Error(t, err, name)
		assertReason(t, err, want, name)

		var se *source.Error
		require.ErrorAs(t, err, &se, name)
		assert.Equal(t, addr, se.Endpoint, name)
	}
}

var (
	everyCall = []string{"State", "Cluster", "Config", "History", "Primary", "Patch", "Switchover", "Failover"}
	// decodingCalls are the calls that decode a JSON body.
	decodingCalls = []string{"State", "Cluster", "Config", "History", "Patch"}
)

// Patroni holds a switchover longer than a read may take, so the request timeout does not
// apply to it; only the context of the caller does.
func TestClient_switchoverIsNotBoundedByRequestTimeout(t *testing.T) {
	p := newPKI(t)
	addr := p.serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)

		_, _ = w.Write([]byte("Successfully switched over to pg-2"))
	}))
	c := newClient(t, p, patroni.Options{RequestTimeout: 100 * time.Millisecond})

	msg, err := c.Switchover(t.Context(), addr, "pg-1", "pg-2")
	require.NoError(t, err)
	assert.Contains(t, msg, "Successfully")

	_, err = c.Failover(t.Context(), addr, "pg-2")
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	_, err = c.Switchover(ctx, addr, "pg-1", "pg-2")
	require.Error(t, err)
	assertReason(t, err, source.ReasonTimeout)
}

func assertReason(t *testing.T, err error, want source.Reason, msg ...any) {
	t.Helper()

	got, ok := source.ReasonOf(err)
	require.True(t, ok, "err is not classified: %v %v", err, msg)
	assert.Equal(t, want, got, "%v: %v", msg, err)
}
