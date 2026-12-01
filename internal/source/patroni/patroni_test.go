package patroni_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/webitel/webitel-dcctl/internal/config"
	"github.com/webitel/webitel-dcctl/internal/source"
	"github.com/webitel/webitel-dcctl/internal/source/patroni"
)

type recorded struct {
	method, path, contentType, user, pass, body string
	hasAuth                                     bool
}

type recorder struct {
	mu   sync.Mutex
	reqs []recorded
}

func (r *recorder) handler(status int, resp string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		user, pass, ok := req.BasicAuth()

		r.mu.Lock()
		r.reqs = append(r.reqs, recorded{
			method: req.Method, path: req.URL.Path, contentType: req.Header.Get("Content-Type"),
			user: user, pass: pass, hasAuth: ok || req.Header.Get("Authorization") != "", body: string(body),
		})
		r.mu.Unlock()

		w.WriteHeader(status)
		_, _ = w.Write([]byte(resp))
	})
}

func TestFromConfig(t *testing.T) {
	f := newFleet(t)
	r := &fakeResolver{}

	cfg := config.Serve{
		TLS:    config.TLS{CA: f.p.caFile},
		Status: config.Status{RequestTimeout: time.Second},
		Patroni: config.Patroni{
			Scope:     "webitel-postgres",
			Username:  "patroni",
			Password:  testPassword,
			Endpoints: []string{f.leader},
		},
	}

	c, err := patroni.FromConfig(cfg, "dc_b", r)
	require.NoError(t, err)

	got, _, err := c.Discover(t.Context())
	require.NoError(t, err)
	assert.Len(t, got, 3, "patroni.endpoints are the seeds")
	assert.Empty(t, r.gotName, "static endpoints win over Consul")

	cfg.TLS.CA = ""
	_, err = patroni.FromConfig(cfg, "dc_b", r)
	require.Error(t, err, "tls.ca is required")
}

func TestNew_validates(t *testing.T) {
	_, err := patroni.New(patroni.Options{})
	require.Error(t, err, "CA file is required")

	_, err = patroni.New(patroni.Options{CAFile: "testdata/missing.pem"})
	require.Error(t, err)

	bad := t.TempDir() + "/bad.pem"
	require.NoError(t, os.WriteFile(bad, []byte("not a pem"), 0o600))

	_, err = patroni.New(patroni.Options{CAFile: bad})
	require.Error(t, err)
}

func TestClient_readsAreAnonymous(t *testing.T) {
	p := newPKI(t)
	rec := &recorder{}
	addr := p.serve(t, rec.handler(http.StatusOK, `{"members":[],"patroni":{}}`))
	c := newClient(t, p, patroni.Options{Username: "patroni", Password: testPassword})
	ctx := t.Context()

	_, _ = c.State(ctx, addr)
	_, _ = c.Cluster(ctx, addr)
	_, _ = c.Primary(ctx, addr)
	_, _ = c.Config(ctx, addr)
	_, _ = c.History(ctx, addr)

	require.Len(t, rec.reqs, 5)

	for _, got := range rec.reqs {
		assert.Equal(t, http.MethodGet, got.method)
		assert.False(t, got.hasAuth, "GET %s must not carry credentials", got.path)
	}
}

func TestClient_errorsNeverLeakPassword(t *testing.T) {
	p := newPKI(t)
	other := newPKI(t)

	tests := []struct {
		name string
		addr func(t *testing.T) string
	}{
		{name: "401", addr: func(t *testing.T) string {
			t.Helper()

			return p.serve(t, (&recorder{}).handler(http.StatusUnauthorized, "bad credentials"))
		}},
		{name: "500", addr: func(t *testing.T) string {
			t.Helper()

			return p.serve(t, (&recorder{}).handler(http.StatusInternalServerError, "boom"))
		}},
		{name: "refused", addr: deadAddr},
		{name: "untrusted", addr: func(t *testing.T) string {
			t.Helper()

			return other.serve(t, (&recorder{}).handler(http.StatusOK, "{}"))
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newClient(t, p, patroni.Options{Username: "patroni", Password: testPassword})
			addr := tt.addr(t)
			all := calls(t, c, addr)

			for _, name := range []string{"Patch", "Switchover", "Failover"} {
				err := all[name]()
				require.Error(t, err, name)
				assert.NotContains(t, err.Error(), testPassword, name)
			}
		})
	}
}

func TestClient_statusErrorBodyIsHardened(t *testing.T) {
	p := newPKI(t)

	body := "bad\r\nINJECTED \x1b[31mred\x00 " + string([]byte{0xff, 0xfe}) + strings.Repeat("я", 300)
	addr := p.serve(t, (&recorder{}).handler(http.StatusBadRequest, body))

	_, err := newClient(t, p, patroni.Options{}).Config(t.Context(), addr)
	require.Error(t, err)

	msg := err.Error()
	assert.True(t, utf8.ValidString(msg), "valid UTF-8")
	assert.NotContains(t, msg, "\n")
	assert.NotContains(t, msg, "\r")
	assert.NotContains(t, msg, "\x1b")
	assert.NotContains(t, msg, "\x00")
	assert.Contains(t, msg, "badINJECTED")
	assert.Less(t, len(msg), 600, "the body is cut")
}

func TestClient_transportErrors(t *testing.T) {
	p := newPKI(t)
	other := newPKI(t)

	tests := []struct {
		name    string
		client  func(t *testing.T) *patroni.Client
		handler http.HandlerFunc
		addr    string
		want    source.Reason
	}{
		{name: "refused", addr: deadAddr(t), want: source.ReasonRefused},
		{
			name: "untrusted_certificate",
			client: func(t *testing.T) *patroni.Client {
				t.Helper()

				return newClient(t, other, patroni.Options{})
			},
			handler: func(w http.ResponseWriter, _ *http.Request) { serveJSON(w, []byte("{}")) },
			want:    source.ReasonTLS,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newClient(t, p, patroni.Options{})
			if tt.client != nil {
				c = tt.client(t)
			}

			addr := tt.addr
			if tt.handler != nil {
				addr = p.serve(t, tt.handler)
			}

			requireClassified(t, c, addr, everyCall, tt.want)
		})
	}

	t.Run("timeout", func(t *testing.T) {
		release := make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })

		addr := p.serve(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		t.Cleanup(releaseOnce) // runs before the server is closed

		c := newClient(t, p, patroni.Options{RequestTimeout: 100 * time.Millisecond})
		bounded := []string{"State", "Cluster", "Config", "History", "Primary", "Patch"}
		requireClassified(t, c, addr, bounded, source.ReasonTimeout)
	})
}

func TestClient_statusErrors(t *testing.T) {
	p := newPKI(t)

	tests := []struct {
		name   string
		status int
		skip   []string
		want   source.Reason
	}{
		{name: "401", status: http.StatusUnauthorized, want: source.ReasonAuth},
		{name: "403", status: http.StatusForbidden, want: source.ReasonAuth},
		// 503 is the answer of GET /primary on any member that is not the primary.
		{name: "503", status: http.StatusServiceUnavailable, skip: []string{"Primary"}, want: source.ReasonHTTP},
		{name: "500", status: http.StatusInternalServerError, want: source.ReasonHTTP},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			addr := p.serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tt.status) }))
			only := slices.DeleteFunc(slices.Clone(everyCall), func(n string) bool { return slices.Contains(tt.skip, n) })

			requireClassified(t, newClient(t, p, patroni.Options{}), addr, only, tt.want)
		})
	}
}

func TestClient_decodeErrors(t *testing.T) {
	p := newPKI(t)

	tests := []struct {
		name string
		body string
	}{
		{name: "malformed_json", body: `{"role":`},
		{name: "empty_body", body: ``},
		{name: "wrong_type", body: `"oops"`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			addr := p.serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { serveJSON(w, []byte(tt.body)) }))

			requireClassified(t, newClient(t, p, patroni.Options{}), addr, decodingCalls, source.ReasonInvalid)
		})
	}
}

func TestClient_canceledStaysUnclassified(t *testing.T) {
	p := newPKI(t)
	addr := p.serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { serveJSON(w, []byte("{}")) }))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := newClient(t, p, patroni.Options{}).State(ctx, addr)
	require.ErrorIs(t, err, context.Canceled)

	_, ok := source.ReasonOf(err)
	assert.False(t, ok)
}

func TestClient_responseSizeIsBounded(t *testing.T) {
	p := newPKI(t)
	addr := p.serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		buf := make([]byte, 1<<20)

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"x":"`))

		for range 8 {
			_, _ = w.Write(buf)
		}
	}))

	_, err := newClient(t, p, patroni.Options{}).Config(t.Context(), addr)
	require.Error(t, err)
	assertReason(t, err, source.ReasonInvalid)
}

// Plain HTTP on a TLS-only member is a TLS failure, not an unreachable endpoint.
func TestClient_plainHTTPMemberIsTLS(t *testing.T) {
	p := newPKI(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { serveJSON(w, []byte("{}")) }))
	t.Cleanup(srv.Close)

	addr := strings.TrimPrefix(srv.URL, "http://")
	requireClassified(t, newClient(t, p, patroni.Options{}), addr, everyCall, source.ReasonTLS)
}

// A body cut short by the server is an invalid response.
func TestClient_truncatedBodyIsInvalid(t *testing.T) {
	p := newPKI(t)
	addr := p.serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"members":[`))
	}))

	requireClassified(t, newClient(t, p, patroni.Options{}), addr, decodingCalls, source.ReasonInvalid)
}
