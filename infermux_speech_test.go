package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/configstore"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/server"
	"github.com/mostlygeek/llama-swap/internal/store/sqlite"
)

// Through the daemon, a speech request asking for Opus reaches a model
// whose file declares speech_sample_rate as a request for streamed PCM,
// and one whose file declares none as a request for a WAV; the client gets
// Ogg Opus of the model's speech either way (0033). The Active tab plays that,
// and the raw PCM a client streams itself, at the declared rate (0031, 7).
func TestSpeechAskedForAsOpusIsEncodedByTheHostThatRunsIt(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Fatalf("ffmpeg is not on PATH: %v", err)
	}
	const rate = 24000
	pcm := make([]byte, 2*rate)
	for i := range rate {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(int16(8000*math.Sin(2*math.Pi*440*float64(i)/rate))))
	}
	var mu sync.Mutex
	asked := map[string]map[string]any{}
	fake := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/speech" {
			return // health
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		asked[body["model"].(string)] = body
		mu.Unlock()
		if body["stream_format"] == "audio" {
			rw.Header().Set("Content-Type", "application/octet-stream")
			rw.Write(pcm)
			return
		}
		var b bytes.Buffer
		b.WriteString("RIFF")
		binary.Write(&b, binary.LittleEndian, uint32(36+len(pcm)))
		b.WriteString("WAVEfmt ")
		for _, v := range []any{uint32(16), uint16(1), uint16(1), uint32(rate), uint32(rate * 2), uint16(2), uint16(16)} {
			binary.Write(&b, binary.LittleEndian, v)
		}
		b.WriteString("data")
		binary.Write(&b, binary.LittleEndian, uint32(len(pcm)))
		b.Write(pcm)
		rw.Header().Set("Content-Type", "audio/wav")
		rw.Write(b.Bytes())
	}))
	defer fake.Close()

	dir := t.TempDir()
	t.Setenv("STATE_DIRECTORY", dir)
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := configstore.Sign(map[string][]byte{
		"infermux.yaml":     []byte("hosts:\n  test:\n    url: http://127.0.0.1:1\n    devices:\n      gpu: {kind: gpu}\nbalance:\n  tts: [test/gpu]\n  plain: [test/gpu]\n"),
		"models/tts.yaml":   []byte("cmd: sleep 3600\nproxy: " + fake.URL + "\nspeech_sample_rate: 24000\n"),
		"models/plain.yaml": []byte("cmd: sleep 3600\nproxy: " + fake.URL + "\n"),
	}, priv, "test", nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	seed := filepath.Join(dir, "seed")
	if err := configstore.WriteBundle(seed, bundle); err != nil {
		t.Fatal(err)
	}
	*flagConfigTrustedKeys, *flagConfigSeed = write("trusted", configstore.PublicKeyString(pub)+"\n"), seed
	t.Cleanup(func() { *flagConfigTrustedKeys, *flagConfigSeed = "", "" })
	reloadSignal = func() {}
	t.Cleanup(func() { reloadSignal = func() { syscall.Kill(os.Getpid(), syscall.SIGHUP) } })
	t.Cleanup(func() { gateWarden.Store(nil) })

	cfg, err := config.LoadConfigFromReader(strings.NewReader("healthCheckTimeout: 15\nperformance:\n  disabled: true\nmodels:\n" +
		"  tts:\n    cmd: sleep 3600\n    proxy: " + fake.URL + "\n" +
		"  plain:\n    cmd: sleep 3600\n    proxy: " + fake.URL + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := sqlite.New("", "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	logs := logmon.NewGroup(io.Discard, true, true, true)
	srv, err := server.New(cfg, logs, nil, st, server.BuildInfo{}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown(5 * time.Second)
	httpServer := &http.Server{Handler: srv}
	wfile := write("warden.yaml", "host: test\npolicy:\n  enabled: false\n")
	stop := startWarden(wfile, "", filepath.Join(dir, "derived"), httpServer, func() *server.Server { return srv }, logs.ProxyLogs)
	defer stop()
	front := httptest.NewServer(httpServer.Handler)
	defer front.Close()

	for model, want := range map[string][2]any{"tts": {"pcm", "audio"}, "plain": {"wav", nil}} {
		resp, err := http.Post(front.URL+"/v1/audio/speech", "application/json",
			strings.NewReader(`{"model":"`+model+`","input":"Hello.","response_format":"opus","voice_ref":{"type":"path","path":"/v.wav"}}`))
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "audio/ogg" {
			t.Fatalf("%s: %d %q %q", model, resp.StatusCode, resp.Header.Get("Content-Type"), got[:min(len(got), 300)])
		}
		decode := exec.Command("ffmpeg", "-nostdin", "-loglevel", "error", "-f", "ogg", "-i", "pipe:0", "-f", "s16le", "-ar", "48000", "-ac", "1", "pipe:1")
		decode.Env = append(os.Environ(), "LD_LIBRARY_PATH=")
		decode.Stdin = bytes.NewReader(got)
		out, err := decode.Output()
		if seconds := float64(len(out)) / 2 / 48000; err != nil || math.Abs(seconds-1) > 0.1 {
			t.Errorf("%s: the Opus plays %.3f s (%v), want 1.0 s", model, seconds, err)
		}
		mu.Lock()
		body := asked[model]
		mu.Unlock()
		if body["response_format"] != want[0] || body["stream_format"] != want[1] || body["voice_ref"] == nil {
			t.Errorf("%s was asked %v", model, body)
		}
		if status, contentType, held := heldReply(t, front.URL); status != 200 || contentType != "audio/ogg" || !bytes.Equal(held, got) {
			t.Errorf("%s: the board plays %d %q, %d bytes, want the client's %d of audio/ogg", model, status, contentType, len(held), len(got))
		}
	}

	resp, err := http.Post(front.URL+"/v1/audio/speech", "application/json", strings.NewReader(`{"model":"tts","input":"Hello.","response_format":"pcm","stream_format":"audio"}`))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	status, contentType, held := heldReply(t, front.URL)
	if status != 200 || contentType != "audio/wav" || len(held) != 44+len(pcm) || binary.LittleEndian.Uint32(held[24:]) != rate || !bytes.Equal(held[44:], pcm) {
		t.Errorf("raw PCM: the board plays %d %q, %d bytes, want a WAV of the %d at %d Hz", status, contentType, len(held), len(pcm), rate)
	}
}

// heldReply is the audio the board holds for the newest request's reply. The
// board ends a request just after its client has the last byte.
func heldReply(t *testing.T, url string) (int, string, []byte) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		entries, _ := liveSnapshot(t, url)
		if newest := entries[len(entries)-1]; newest.Done {
			resp, err := http.Get(fmt.Sprintf("%s/warden/live/%d/response", url, newest.ID))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			held, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, resp.Header.Get("Content-Type"), held
		}
		if time.Now().After(deadline) {
			t.Fatal("the newest request never ended on the board")
		}
	}
}
