// Package speech answers a speech request that asks for Ogg Opus, which no
// model server here writes, by encoding the model's own audio through
// ffmpeg (0033).
package speech

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/mostlygeek/llama-swap/internal/named"
)

// Path is the one route encoded: OpenAI's speech endpoint, llama-swap's
// /v1/audio/speech.
const Path = "/v1/audio/speech"

// Opus is the response_format that asks for it: OpenAI's value, Opus in Ogg.
const Opus = "opus"

// Encoder sits just above llama-swap (0033). It sees a request for a model
// this host runs, never another host's, which reaches that host with
// response_format "opus" and is encoded there.
type Encoder struct {
	// Model reports whether llama-swap here runs requested as a local model,
	// and the sample rate of the raw PCM that model streams, 0 when its
	// model file declares none (speech_sample_rate).
	Model func(requested string) (rate int, local bool)
	// FFmpeg is the ffmpeg to run, "ffmpeg" from PATH when empty.
	FFmpeg string
	Logf   func(format string, args ...any)
}

// Args is ffmpeg's command line after the program: input in the form the
// model was asked for, Opus at 64 kb/s out, in Ogg pages of at most 100 ms,
// each written to the pipe as it is made. rate 0 reads a WAV.
func Args(rate int) []string {
	in := []string{"-f", "wav"}
	if rate > 0 {
		in = []string{"-f", "s16le", "-ar", strconv.Itoa(rate), "-ac", "1"}
	}
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error"}
	args = append(args, in...)
	return append(args, "-i", "pipe:0",
		"-c:a", "libopus", "-b:a", "64k",
		"-f", "ogg", "-page_duration", "100000", "-flush_packets", "1",
		"pipe:1")
}

// maxBody bounds the request read to find response_format. A voice_ref
// inline is at most 5 MiB of WAV, 6.7 MiB as base64.
const maxBody = 32 << 20

// Wrap encodes a POST to Path whose body asks for response_format "opus"
// for a local model, and passes every other request to next untouched.
func (e *Encoder) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != Path || r.Body == nil {
			next.ServeHTTP(rw, r)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
		r.Body.Close()
		if err != nil {
			http.Error(rw, "infermux: the request's body could not be read: "+err.Error(), http.StatusBadRequest)
			return
		}
		if len(raw) > maxBody {
			http.Error(rw, "infermux: a speech request's body is at most 32 MiB", http.StatusRequestEntityTooLarge)
			return
		}
		body, rate, ok := e.rewrite(r, raw)
		if !ok {
			r.Body = io.NopCloser(bytes.NewReader(raw))
			next.ServeHTTP(rw, r)
			return
		}
		e.encode(rw, r, next, body, rate)
	})
}

// rewrite is the body the model is asked with, when raw asks for opus for
// a local model: raw PCM streamed when the model declares its rate, a WAV
// otherwise. Every other field goes as the client sent it.
func (e *Encoder) rewrite(r *http.Request, raw []byte) ([]byte, int, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil, 0, false
	}
	var format, model string
	if json.Unmarshal(fields["response_format"], &format) != nil || format != Opus {
		return nil, 0, false
	}
	if json.Unmarshal(fields["model"], &model) != nil {
		return nil, 0, false
	}
	// The name the warden checked, where a body has two: it reads the first,
	// and Unmarshal keeps the last.
	if checked, ok := named.Model(r); ok {
		model = checked
		fields["model"], _ = json.Marshal(model)
	}
	rate, local := e.Model(model)
	if !local {
		return nil, 0, false
	}
	delete(fields, "stream")
	delete(fields, "stream_format")
	if rate > 0 {
		fields["response_format"] = json.RawMessage(`"pcm"`)
		fields["stream_format"] = json.RawMessage(`"audio"`)
	} else {
		fields["response_format"] = json.RawMessage(`"wav"`)
	}
	body, err := json.Marshal(fields)
	if err != nil {
		return nil, 0, false
	}
	return body, rate, true
}

func (e *Encoder) encode(rw http.ResponseWriter, r *http.Request, next http.Handler, body []byte, rate int) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	req := r.Clone(ctx)
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	req.Header.Set("Content-Length", strconv.Itoa(len(body)))
	w := &writer{rw: rw, e: e, ctx: ctx, cancel: cancel, rate: rate, model: modelOf(body)}
	// After a panic too, such as the proxy's ErrAbortHandler when the model
	// or the client went away: nothing may write to rw once this returns.
	defer w.finish()
	next.ServeHTTP(w, req)
}

func modelOf(body []byte) string {
	var b struct{ Model string }
	json.Unmarshal(body, &b)
	return b.Model
}

func (e *Encoder) logf(format string, args ...any) {
	if e.Logf != nil {
		e.Logf(format, args...)
	}
}

// writer takes the model's answer. A status other than 200 passes through
// to rw as it came, with its headers and body. A 200 goes to ffmpeg's
// stdin, and a goroutine writes what ffmpeg makes to rw.
type writer struct {
	rw     http.ResponseWriter
	e      *Encoder
	ctx    context.Context
	cancel context.CancelFunc
	rate   int
	model  string

	// decided is set by the first status that is not interim; through
	// passes the answer on as it came.
	decided bool
	through bool
	// failed is the error a Write returns once the encoding cannot go on.
	failed error
	// own is the header the model's side writes to once the 200 went out,
	// so nothing on this goroutine touches rw while pump writes to it.
	own http.Header

	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stderr *capped
	pumped sync.WaitGroup
	wrote  int64
	// closing is set once the model's answer has ended, so ffmpeg's end
	// after it is the encoding's own.
	closing atomic.Bool
}

func (w *writer) Header() http.Header {
	if w.own != nil {
		return w.own
	}
	return w.rw.Header()
}

func (w *writer) WriteHeader(status int) {
	if w.decided {
		return
	}
	if status >= 100 && status < 200 && status != http.StatusSwitchingProtocols {
		w.rw.WriteHeader(status)
		return
	}
	w.decided = true
	if status != http.StatusOK {
		w.through = true
		w.rw.WriteHeader(status)
		return
	}
	if err := w.start(); err != nil {
		w.e.logf("Speech for %s not encoded to Opus: %v", w.model, err)
		w.failed = err
		w.cancel()
		h := w.rw.Header()
		for k := range h {
			delete(h, k)
		}
		w.own = http.Header{}
		http.Error(w.rw, "infermux: the answer could not be encoded to Opus: "+err.Error(), http.StatusBadGateway)
		return
	}
	h := w.rw.Header()
	h.Set("Content-Type", "audio/ogg")
	h.Del("Content-Length")
	h.Del("Content-Encoding")
	w.rw.WriteHeader(http.StatusOK)
	w.own = h.Clone()
}

func (w *writer) Write(b []byte) (int, error) {
	if !w.decided {
		w.WriteHeader(http.StatusOK)
	}
	if w.through {
		return w.rw.Write(b)
	}
	if w.failed != nil {
		return 0, w.failed
	}
	n, err := w.stdin.Write(b)
	if err != nil {
		w.failed = fmt.Errorf("ffmpeg stopped taking audio: %w", err)
		return n, w.failed
	}
	return n, nil
}

// Flush passes on only an answer that passes through. An encoded one is
// flushed by pump, page by page.
func (w *writer) Flush() {
	if w.through {
		http.NewResponseController(w.rw).Flush()
	}
}

func (w *writer) start() error {
	program := w.e.FFmpeg
	if program == "" {
		program = "ffmpeg"
	}
	cmd := exec.CommandContext(w.ctx, program, Args(w.rate)...)
	cmd.Env = withoutLibraryPath(os.Environ())
	w.stderr = &capped{max: 4096}
	cmd.Stderr = w.stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	w.cmd, w.stdin = cmd, stdin
	w.pumped.Add(1)
	go w.pump(stdout)
	return nil
}

// pump writes ffmpeg's pages to the client as they come. A client gone
// cancels the model's request and ffmpeg with it, and so does an ffmpeg
// that ends while the model still speaks, which would otherwise leave the
// client waiting for pages that never come.
func (w *writer) pump(stdout io.Reader) {
	defer w.pumped.Done()
	defer func() {
		if !w.closing.Load() {
			w.cancel()
		}
	}()
	rc := http.NewResponseController(w.rw)
	buf := make([]byte, 32<<10)
	for {
		n, err := stdout.Read(buf)
		if n > 0 {
			if _, werr := w.rw.Write(buf[:n]); werr != nil {
				w.cancel()
				io.Copy(io.Discard, stdout)
				return
			}
			w.wrote += int64(n)
			rc.Flush()
		}
		if err != nil {
			return
		}
	}
}

// finish ends ffmpeg's input, waits for its last page to reach the client
// and for ffmpeg to exit, and logs a failure with what ffmpeg said.
func (w *writer) finish() {
	if w.cmd == nil {
		return
	}
	w.closing.Store(true)
	w.stdin.Close()
	w.pumped.Wait()
	err := w.cmd.Wait()
	switch {
	case err != nil && w.ctx.Err() != nil && w.wrote == 0 && w.stderr.Len() > 0:
		w.e.logf("Speech for %s: ffmpeg ended before any Opus: %v: %s", w.model, err, bytes.TrimSpace(w.stderr.Bytes()))
	case w.ctx.Err() != nil:
	case err != nil:
		w.e.logf("Speech for %s: ffmpeg failed after %d bytes of Opus: %v: %s", w.model, w.wrote, err, bytes.TrimSpace(w.stderr.Bytes()))
	case w.wrote == 0:
		w.e.logf("Speech for %s: the model's answer held no audio to encode", w.model)
	}
}

// capped keeps the first max bytes written to it.
type capped struct {
	mu  sync.Mutex
	max int
	b   bytes.Buffer
}

func (c *capped) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if room := c.max - c.b.Len(); room > 0 {
		c.b.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

func (c *capped) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.b.Len()
}

func (c *capped) Bytes() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return bytes.Clone(c.b.Bytes())
}

// withoutLibraryPath is env without LD_LIBRARY_PATH. The daemon's wrapper
// sets it to the driver's libraries for NVML, and ffmpeg, built against
// its own glibc, may find a library there that needs a newer one.
func withoutLibraryPath(env []string) []string {
	out := env[:0:0]
	for _, kv := range env {
		if !strings.HasPrefix(kv, "LD_LIBRARY_PATH=") {
			out = append(out, kv)
		}
	}
	return out
}
