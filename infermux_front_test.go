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
	// plain is llama-swap alone.
	plain   http.Handler
	mu      sync.Mutex
	reached []string
}

func newFrontRig(t testing.TB) *frontRig {
	t.Helper()
	g := &frontRig{t: t}
	backend := func(name string) string {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			// Not InferMux's own requests: is the model ready, what does the peer list.
			if r.Header.Get("X-InferMux") != "" {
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
	wfile := write("warden.yaml", "host: test\nkeys_file: keys.yaml\nstuck: {escalate_after: 2, escalate_to: other}\n")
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
	st, err := sqlite.New("", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	logs := logmon.NewGroup(io.Discard, true, true, true)
	srv, err := server.New(cfg, logs, nil, st, server.BuildInfo{}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Shutdown(5 * time.Second) })
	httpServer := &http.Server{Handler: srv}
	t.Cleanup(startWarden(wfile, "", "", httpServer, func() *server.Server { return srv }, logs.ProxyLogs))
	g.handler, g.plain = httpServer.Handler, srv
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
	for _, c := range []struct {
		name, key, method, path string
		length                  int64
		err                     error
		status                  int
		read                    bool
	}{
		{"no key", "", "POST", chatPath, -1, io.ErrUnexpectedEOF, 401, false},
		{"a key nobody has", "guess", "POST", chatPath, -1, io.ErrUnexpectedEOF, 401, false},
		{"a route with no key", "", "POST", "/health", -1, io.ErrUnexpectedEOF, 405, false},
		{"a preflight", "", "OPTIONS", chatPath, -1, io.ErrUnexpectedEOF, 204, false},
		{"declared too long", "me", "POST", chatPath, 250<<20 + 1, io.ErrUnexpectedEOF, 413, false},
		{"found too long", "me", "POST", chatPath, -1, &http.MaxBytesError{Limit: 250 << 20}, 413, true},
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

// ask is a request as the tables below name it.
func ask(method, path, contentType, body string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	r.Header.Set("X-InferMux", "1")
	return r
}

const (
	chatPath = "/v1/chat/completions"
	asJSON   = "application/json"
	asForm   = "application/x-www-form-urlencoded"
)

// The warden and llama-swap read one model from a request, however it is
// named, and a GET that reaches a model is held to the allow list too.
func TestTheAllowListHoldsForTheModelServed(t *testing.T) {
	g := newFrontRig(t)
	for _, c := range []struct {
		name, method, path, contentType, body string
		status                                int
		reached                               string
	}{
		{"its model", "POST", chatPath, asJSON, `{"model":"chat"}`, 200, "chat"},
		{"its model, sent as curl -d sends it", "POST", chatPath, asForm, `{"model":"chat"}`, 200, "chat"},
		{"another", "POST", chatPath, asJSON, `{"model":"other"}`, 403, ""},
		{"its model in the query, another in the body", "POST", chatPath + "?model=chat", "text/plain", `{"model":"cloud/big"}`, 403, ""},
		{"its model in a form in the JSON", "POST", chatPath, asForm, `{"model":"cloud/big","user":"&model=chat&"}`, 403, ""},
		{"two models, its own first", "POST", chatPath, asJSON, `{"model":"chat","model":"other"}`, 200, "chat"},
		{"dikt's warm-up", "GET", "/upstream/chat/health", "", "", 200, "chat"},
		{"another's page", "GET", "/upstream/other/slots", "", "", 403, ""},
		{"another's page, no GET", "PUT", "/upstream/other/slots", "", "", 403, ""},
		{"a cloud's page", "GET", "/upstream/cloud/big/v1/key", "", "", 403, ""},
		{"its model's props", "GET", "/props?model=chat", "", "", 200, "chat"},
		{"another's props", "GET", "/props?model=other", "", "", 403, ""},
		{"another's props by HEAD", "HEAD", "/props?model=other", "", "", 403, ""},
		{"the props of no model", "GET", "/props", "", "", 404, ""},
		{"the list", "GET", "/v1/models", "", "", 200, ""},
		{"no model's route, with one in the query", "GET", "/running?model=other", "", "", 200, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec, reached := g.send("may-chat", ask(c.method, c.path, c.contentType, c.body))
			if rec.Code != c.status || reached != c.reached {
				t.Errorf("answered %d %s and reached %q, want %d and %q", rec.Code, rec.Body, reached, c.status, c.reached)
			}
		})
	}
	// Whatever ffmpeg makes of the stub's answer, the model asked is the one checked.
	speech := ask("POST", "/v1/audio/speech", asJSON, `{"model":"chat","model":"other","input":"hi","response_format":"opus"}`)
	if _, reached := g.send("may-chat", speech); reached != "chat" {
		t.Errorf("speech with two models reached %q, want chat", reached)
	}
}

func TestAPauseHoldsForTheModelServed(t *testing.T) {
	g := newFrontRig(t)
	if rec, _ := g.send("me", ask("POST", "/warden/manual", asJSON, `{"action":"pause"}`)); rec.Code != 200 {
		t.Fatalf("the pause answered %d %s", rec.Code, rec.Body)
	}
	for _, c := range []struct {
		name, key, method, path, contentType, body string
		status                                     int
		reached                                    string
	}{
		{"batch", "nightly", "POST", chatPath, asJSON, `{"model":"chat"}`, 503, ""},
		{"batch, a cloud model in the query", "nightly", "POST", chatPath + "?model=cloud/big", "text/plain", `{"model":"chat"}`, 503, ""},
		{"batch, a model's page", "nightly", "GET", "/upstream/chat/health", "", "", 503, ""},
		{"batch, a cloud model", "nightly", "POST", chatPath, asJSON, `{"model":"cloud/big"}`, 200, "cloud"},
		{"batch, a cloud model's page", "nightly", "GET", "/upstream/cloud/big/v1/key", "", "", 200, "cloud"},
		{"batch, the list", "nightly", "GET", "/v1/models", "", "", 200, ""},
		{"dikt's warm-up", "may-chat", "GET", "/upstream/chat/health", "", "", 200, "chat"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec, reached := g.send(c.key, ask(c.method, c.path, c.contentType, c.body))
			if rec.Code != c.status || reached != c.reached {
				t.Errorf("answered %d %s and reached %q, want %d and %q", rec.Code, rec.Body, reached, c.status, c.reached)
			}
		})
	}
	// The warm-up is not the user's traffic, which would hold off an unload.
	rec, _ := g.send("me", ask("GET", "/warden/verdict", "", ""))
	if !strings.Contains(rec.Body.String(), `"last_interactive": null`) {
		t.Errorf("a warm-up counted as interactive: %s", rec.Body)
	}
}

// A layer that puts another model in the request notes it, so those after it
// follow the new one: here the stronger model a stuck agent goes to (0015).
func TestAStuckAgentReachesTheModelItIsSentTo(t *testing.T) {
	g := newFrontRig(t)
	const call = `{"type":"function_call","call_id":"c","name":"ls","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":"x"}`
	body := `{"model":"chat","input":[{"role":"user","content":"hi"},` + call + "," + call + "," + call + `]}`
	if rec, reached := g.send("me", ask("POST", "/v1/responses", asJSON, body)); rec.Code != 200 || reached != "other" {
		t.Fatalf("answered %d %s and reached %q, want 200 and other", rec.Code, rec.Body, reached)
	}
	rec, _ := g.send("me", ask("GET", "/warden/requests", "", ""))
	if got := rec.Body.String(); !strings.Contains(got, "test/other") || strings.Contains(got, "test/chat") {
		t.Errorf("the request is not recorded as other's: %s", got)
	}
}

// What InferMux adds to a request by the size of its body. Until 2026-12-26
// the model was read from the whole body 14 times, llama-swap's own reading
// among them, and since then twice.
func BenchmarkFront_Body(b *testing.B) {
	g := newFrontRig(b)
	for _, kb := range []int{4, 256, 1024, 8192} {
		body := `{"messages":[{"role":"user","content":"` + strings.Repeat("lorem ipsum ", kb*1024/12) + `"}],"model":"chat"}`
		for _, via := range []struct {
			name string
			h    http.Handler
		}{{"llama-swap", g.plain}, {"infermux", g.handler}} {
			b.Run(fmt.Sprintf("%dKB/%s", kb, via.name), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					r := ask("POST", chatPath, asJSON, body)
					r.Header.Set("Authorization", "Bearer me")
					rec := httptest.NewRecorder()
					via.h.ServeHTTP(rec, r)
					if rec.Code != 200 {
						b.Fatal(rec.Code, rec.Body)
					}
				}
			})
		}
	}
}
