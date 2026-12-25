package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/server"
	"github.com/mostlygeek/llama-swap/internal/store/sqlite"
	"github.com/mostlygeek/llama-swap/internal/warden"
)

// frontRig is the daemon's own chain over llama-swap with the local models
// chat and other and the peer cloud's model big, each a server that notes
// what reached it. Its keys are me, may-chat, which is allowed test/chat
// alone, and nightly, a batch key.
type frontRig struct {
	t       testing.TB
	handler http.Handler
	mu      sync.Mutex
	reached []string
}

func newFrontRig(t testing.TB) *frontRig {
	t.Helper()
	g := &frontRig{t: t}
	backend := func(name string) string {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			// llama-swap's own check that a model is ready.
			if r.URL.Path != "/health" || r.Header.Get("Authorization") != "" {
				g.mu.Lock()
				g.reached = append(g.reached, name)
				g.mu.Unlock()
			}
			io.WriteString(w, "{}")
		}))
		t.Cleanup(s.Close)
		return s.URL
	}
	dir := t.TempDir()
	t.Setenv("STATE_DIRECTORY", dir)
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write("keys.yaml", fmt.Sprintf(`keys:
  me: {class: interactive, sha256: %s}
  may-chat: {class: interactive, allow: [test/chat], sha256: %s}
  nightly: {class: batch, sha256: %s}
`, warden.HashKey("me"), warden.HashKey("may-chat"), warden.HashKey("nightly")))
	wfile := write("warden.yaml", "host: test\nkeys_file: keys.yaml\n")
	cfg, err := config.LoadConfigFromReader(strings.NewReader(fmt.Sprintf(`healthCheckTimeout: 15
performance:
  disabled: true
models:
  chat: {cmd: sleep 3600, proxy: %q}
  other: {cmd: sleep 3600, proxy: %q}
peers:
  cloud: {proxy: %q, models: [big]}
`, backend("chat"), backend("other"), backend("cloud"))))
	if err != nil {
		t.Fatal(err)
	}
	st, err := sqlite.New("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	logs := logmon.NewGroup(io.Discard, true, true, true)
	srv, err := server.New(cfg, logs, nil, st, server.BuildInfo{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Shutdown(5 * time.Second) })
	httpServer := &http.Server{Handler: srv}
	t.Cleanup(startWarden(wfile, "", "", httpServer, func() *server.Server { return srv }, logs.ProxyLogs))
	g.handler = httpServer.Handler
	return g
}

// send is one request with a key, "" for none, and the models it reached.
func (g *frontRig) send(key string, r *http.Request) (*httptest.ResponseRecorder, string) {
	g.t.Helper()
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	g.handler.ServeHTTP(rec, r)
	g.mu.Lock()
	defer g.mu.Unlock()
	reached := strings.Join(g.reached, " ")
	g.reached = nil
	return rec, reached
}

// failing is a body whose first read fails, and says so.
type failing struct {
	err  error
	read bool
}

func (f *failing) Read([]byte) (int, error) { f.read = true; return 0, f.err }

func TestABodyIsReadOnlyForAKeyAndUpToTheLimit(t *testing.T) {
	g := newFrontRig(t)
	const chat = "/v1/chat/completions"
	for _, c := range []struct {
		name, key, method, path string
		length                  int64
		err                     error
		status                  int
		read                    bool
	}{
		{"no key", "", "POST", chat, -1, io.ErrUnexpectedEOF, 401, false},
		{"a key nobody has", "guess", "POST", chat, -1, io.ErrUnexpectedEOF, 401, false},
		{"a route with no key", "", "POST", "/health", -1, io.ErrUnexpectedEOF, 405, false},
		{"a preflight", "", "OPTIONS", chat, -1, io.ErrUnexpectedEOF, 204, false},
		{"declared too long", "me", "POST", chat, 250<<20 + 1, io.ErrUnexpectedEOF, 413, false},
		{"found too long", "me", "POST", chat, -1, &http.MaxBytesError{Limit: 250 << 20}, 413, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := &failing{err: c.err}
			r := httptest.NewRequest(c.method, c.path, body)
			r.Header.Set("Content-Type", "application/json")
			r.ContentLength = c.length
			rec, reached := g.send(c.key, r)
			if rec.Code != c.status || body.read != c.read || reached != "" {
				t.Fatalf("answered %d %s, body read %v, reached %q; want %d, read %v", rec.Code, rec.Body, body.read, reached, c.status, c.read)
			}
		})
	}
	// A path that names its model takes a body of any size, as it comes.
	body := &failing{err: errors.New("broke off")}
	r := httptest.NewRequest("POST", "/upstream/chat/upload", io.MultiReader(strings.NewReader("a"), body))
	r.ContentLength = 251 << 20
	if rec, _ := g.send("me", r); rec.Code == http.StatusRequestEntityTooLarge || !body.read {
		t.Fatalf("an upload to /upstream/ answered %d, body read %v", rec.Code, body.read)
	}
}
