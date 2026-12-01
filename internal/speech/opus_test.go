package speech

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// needFFmpeg fails rather than skips: nix build's check and the dev shell
// both put ffmpeg on PATH, and a skipped test is a test nobody ran.
func needFFmpeg(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Fatalf("ffmpeg is not on PATH: %v", err)
	}
}

// tone is seconds of a 440 Hz sine as s16le mono at rate.
func tone(rate int, seconds float64) []byte {
	n := int(float64(rate) * seconds)
	out := make([]byte, 2*n)
	for i := range n {
		v := int16(8000 * math.Sin(2*math.Pi*440*float64(i)/float64(rate)))
		binary.LittleEndian.PutUint16(out[2*i:], uint16(v))
	}
	return out
}

func wav(rate int, samples []byte) []byte {
	var b bytes.Buffer
	b.WriteString("RIFF")
	binary.Write(&b, binary.LittleEndian, uint32(36+len(samples)))
	b.WriteString("WAVEfmt ")
	for _, v := range []any{uint32(16), uint16(1), uint16(1), uint32(rate), uint32(rate * 2), uint16(2), uint16(16)} {
		binary.Write(&b, binary.LittleEndian, v)
	}
	b.WriteString("data")
	binary.Write(&b, binary.LittleEndian, uint32(len(samples)))
	b.Write(samples)
	return b.Bytes()
}

// decodedSeconds is how long the Ogg Opus in ogg plays, decoded by ffmpeg.
func decodedSeconds(t *testing.T, ogg []byte) float64 {
	t.Helper()
	seconds, err := playable(ogg)
	if err != nil {
		t.Fatalf("the answer is not Ogg Opus ffmpeg can decode: %v", err)
	}
	return seconds
}

// playable is how much of ogg, which may end mid-stream, ffmpeg decodes.
func playable(ogg []byte) (float64, error) {
	cmd := exec.Command("ffmpeg", "-nostdin", "-loglevel", "error", "-f", "ogg", "-i", "pipe:0", "-f", "s16le", "-ar", "48000", "-ac", "1", "pipe:1")
	cmd.Env = withoutLibraryPath(os.Environ())
	cmd.Stdin = bytes.NewReader(ogg)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return 0, fmt.Errorf("%v: %s", err, stderr.String())
	}
	return float64(len(out)) / 2 / 48000, nil
}

const ava = `{"model":"drama-3","input":"Hello there.","response_format":"opus","stream":true,` +
	`"voice_ref":{"type":"path","path":"/srv/models/voices/ava.wav"},"reference_text":"A line.",` +
	`"max_tokens":420,"options":{"text_chunk_size":"120"}}`

func encoder(rate int, asked *[]string) *Encoder {
	var mu sync.Mutex
	return &Encoder{Model: func(requested string) (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		if asked != nil {
			*asked = append(*asked, requested)
		}
		return rate, requested == "drama-3"
	}, Logf: func(string, ...any) {}}
}

func decode(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("the model was sent %q: %v", body, err)
	}
	return m
}

// A model that streams PCM is asked for raw PCM, and the client hears Opus
// pages while the model is still speaking: the second half of the speech is
// held back until the client has read Ogg from the first.
func TestEncode_StreamedPagesArriveBeforeTheModelEnds(t *testing.T) {
	needFFmpeg(t)
	const rate = 44100
	first, second := tone(rate, 1.5), tone(rate, 1.5)
	heard := make(chan struct{})
	var sent []byte
	var asked []string
	model := http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		sent, _ = io.ReadAll(r.Body)
		rw.Header().Set("Content-Type", "application/octet-stream")
		rw.WriteHeader(http.StatusOK)
		// In pieces of 0.1 s, as audio.cpp writes a decoded chunk.
		for p := range slices.Chunk(first, rate/5) {
			rw.Write(p)
			http.NewResponseController(rw).Flush()
		}
		select {
		case <-heard:
		case <-time.After(20 * time.Second):
			t.Error("the client heard nothing while the model held the rest of its speech")
		}
		rw.Write(second)
	})
	srv := httptest.NewServer(encoder(rate, &asked).Wrap(model))
	defer srv.Close()

	res, err := http.Post(srv.URL+Path, "application/json", strings.NewReader(ava))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "audio/ogg" {
		t.Fatalf("got %d %q, want 200 audio/ogg", res.StatusCode, res.Header.Get("Content-Type"))
	}
	if res.ContentLength != -1 {
		t.Errorf("Content-Length %d on a stream", res.ContentLength)
	}
	// Every byte read here was made from the first half alone, and it has
	// to hold audio, not only Ogg's two header pages: a second of it.
	var got []byte
	buf := make([]byte, 4096)
	for len(got) < 4 || heardSoFar(got) < 1.0 {
		n, err := res.Body.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			t.Fatalf("after %d bytes: %v", len(got), err)
		}
	}
	if !bytes.HasPrefix(got, []byte("OggS")) {
		t.Fatalf("the first bytes are %q, not an Ogg page", got[:min(len(got), 16)])
	}
	t.Logf("%d bytes of Ogg, %.2f s of speech, before the model's second half", len(got), decodedSeconds(t, got))
	close(heard)
	rest, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, rest...)

	if seconds := decodedSeconds(t, got); math.Abs(seconds-3.0) > 0.1 {
		t.Errorf("the Opus plays %.3f s, want the model's 3.0 s", seconds)
	}
	body := decode(t, sent)
	if body["response_format"] != "pcm" || body["stream_format"] != "audio" {
		t.Errorf("the model was asked for %v / %v, want pcm / audio", body["response_format"], body["stream_format"])
	}
	if _, ok := body["stream"]; ok {
		t.Errorf("the client's stream went on to the model: %s", sent)
	}
	want := decode(t, []byte(ava))
	for _, k := range []string{"model", "input", "voice_ref", "reference_text", "max_tokens", "options"} {
		w, _ := json.Marshal(want[k])
		g, _ := json.Marshal(body[k])
		if !bytes.Equal(w, g) {
			t.Errorf("%s went to the model as %s, the client sent %s", k, g, w)
		}
	}
	if len(asked) != 1 || asked[0] != "drama-3" {
		t.Errorf("the rate was asked for %q", asked)
	}
}

// A model whose file declares no rate is asked for a WAV, which ffmpeg
// reads with its header.
func TestEncode_AModelWithNoRateIsAskedForAWAV(t *testing.T) {
	needFFmpeg(t)
	var sent []byte
	model := http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		sent, _ = io.ReadAll(r.Body)
		audio := wav(24000, tone(24000, 2))
		rw.Header().Set("Content-Type", "audio/wav")
		rw.Write(audio)
	})
	srv := httptest.NewServer(encoder(0, nil).Wrap(model))
	defer srv.Close()
	res, err := http.Post(srv.URL+Path, "application/json", strings.NewReader(ava))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "audio/ogg" {
		t.Fatalf("got %d %q: %q", res.StatusCode, res.Header.Get("Content-Type"), got[:min(len(got), 200)])
	}
	if seconds := decodedSeconds(t, got); math.Abs(seconds-2.0) > 0.1 {
		t.Errorf("the Opus plays %.3f s, want 2.0 s", seconds)
	}
	body := decode(t, sent)
	_, stream := body["stream"]
	_, format := body["stream_format"]
	if body["response_format"] != "wav" || stream || format {
		t.Errorf("the model was sent %s, want response_format wav and no stream", sent)
	}
}

// The model's refusal reaches the client as the model wrote it: status,
// headers and body, and ffmpeg is never started (it does not exist here).
func TestEncode_ANon200PassesThroughUnchanged(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusInternalServerError, http.StatusBadRequest, http.StatusNotFound} {
		model := http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			rw.Header().Set("Content-Type", "application/json")
			rw.Header().Set("Retry-After", "30")
			rw.Header().Set("X-InferMux-Absent", "gpu")
			rw.WriteHeader(status)
			rw.Write([]byte(`{"error":"gpu_no_room"}`))
		})
		enc := encoder(44100, nil)
		enc.FFmpeg = "/nonexistent/ffmpeg"
		srv := httptest.NewServer(enc.Wrap(model))
		res, err := http.Post(srv.URL+Path, "application/json", strings.NewReader(ava))
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(res.Body)
		res.Body.Close()
		srv.Close()
		if res.StatusCode != status || string(got) != `{"error":"gpu_no_room"}` ||
			res.Header.Get("Content-Type") != "application/json" || res.Header.Get("Retry-After") != "30" ||
			res.Header.Get("X-InferMux-Absent") != "gpu" {
			t.Errorf("%d came back as %d %v %q", status, res.StatusCode, res.Header, got)
		}
	}
}

// Only a POST to the speech route asking for opus, for a local model, is
// touched. Everything else reaches the model byte for byte.
func TestEncode_EveryOtherRequestIsUntouched(t *testing.T) {
	cases := []struct{ method, path, body string }{
		{"POST", Path, `{"model":"drama-3","input":"x","response_format":"wav"}`},
		{"POST", Path, `{"model":"drama-3","input":"x"}`},
		{"POST", Path, `{"model":"zbox/drama-3","input":"x","response_format":"opus"}`},
		{"POST", Path, `{"model":"drama-3","input":"x","response_format":"opus"`},
		{"POST", "/v1/chat/completions", `{"model":"drama-3","response_format":"opus"}`},
		{"POST", "/upstream/drama-3/v1/audio/speech", ava},
		{"GET", Path, ""},
	}
	for _, c := range cases {
		var sent []byte
		model := http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if r.Body != nil {
				sent, _ = io.ReadAll(r.Body)
			}
			rw.Header().Set("Content-Type", "audio/wav")
			rw.Write([]byte("RIFF as the model wrote it"))
		})
		srv := httptest.NewServer(encoder(44100, nil).Wrap(model))
		req, _ := http.NewRequest(c.method, srv.URL+c.path, strings.NewReader(c.body))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(res.Body)
		res.Body.Close()
		srv.Close()
		if string(sent) != c.body || string(got) != "RIFF as the model wrote it" || res.Header.Get("Content-Type") != "audio/wav" {
			t.Errorf("%s %s %s: the model got %q and the client %q %q", c.method, c.path, c.body, sent, res.Header.Get("Content-Type"), got)
		}
	}
}

// Without ffmpeg the client gets a 502 that says so, and the model's
// request is cancelled.
func TestEncode_NoFFmpegAnswers502(t *testing.T) {
	cancelled := make(chan struct{})
	model := http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		rw.WriteHeader(http.StatusOK)
		_, err := rw.Write(tone(44100, 0.1))
		select {
		case <-r.Context().Done():
			close(cancelled)
		case <-time.After(5 * time.Second):
		}
		if err == nil {
			t.Error("a write after ffmpeg failed to start succeeded")
		}
	})
	enc := encoder(44100, nil)
	enc.FFmpeg = "/nonexistent/ffmpeg"
	srv := httptest.NewServer(enc.Wrap(model))
	defer srv.Close()
	res, err := http.Post(srv.URL+Path, "application/json", strings.NewReader(ava))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusBadGateway || !strings.Contains(string(got), "could not be encoded to Opus") {
		t.Errorf("got %d %q", res.StatusCode, got)
	}
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Error("the model's request was not cancelled")
	}
}

// A client that goes away mid-speech cancels the model's request, and the
// handler returns, ffmpeg and all.
func TestEncode_AClientGoneStopsTheModel(t *testing.T) {
	needFFmpeg(t)
	cancelled := make(chan struct{})
	returned := make(chan struct{})
	model := http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		rw.WriteHeader(http.StatusOK)
		for {
			if _, err := rw.Write(tone(44100, 0.2)); err != nil {
				break
			}
			http.NewResponseController(rw).Flush()
			select {
			case <-r.Context().Done():
				close(cancelled)
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
		<-r.Context().Done()
		close(cancelled)
	})
	handler := encoder(44100, nil).Wrap(model)
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		defer close(returned)
		handler.ServeHTTP(rw, r)
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", srv.URL+Path, strings.NewReader(ava))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	if _, err := io.ReadFull(res.Body, buf); err != nil {
		t.Fatal(err)
	}
	cancel()
	res.Body.Close()
	for name, ch := range map[string]chan struct{}{"the model's request cancelled": cancelled, "the handler returned": returned} {
		select {
		case <-ch:
		case <-time.After(10 * time.Second):
			t.Errorf("not seen: %s", name)
		}
	}
}

func heardSoFar(ogg []byte) float64 {
	seconds, _ := playable(ogg)
	return seconds
}

// An ffmpeg that ends while the model still speaks cancels the model's
// request, so the client is not left waiting for pages that never come.
func TestEncode_AnFFmpegThatEndsStopsTheModel(t *testing.T) {
	quits, err := exec.LookPath("false")
	if err != nil {
		t.Fatal(err)
	}
	cancelled := make(chan struct{})
	model := http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		rw.WriteHeader(http.StatusOK)
		select {
		case <-r.Context().Done():
			close(cancelled)
		case <-time.After(10 * time.Second):
		}
	})
	enc := encoder(44100, nil)
	enc.FFmpeg = quits
	srv := httptest.NewServer(enc.Wrap(model))
	defer srv.Close()
	res, err := http.Post(srv.URL+Path, "application/json", strings.NewReader(ava))
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(res.Body)
	res.Body.Close()
	select {
	case <-cancelled:
	default:
		t.Error("the model's request outlived ffmpeg")
	}
}

// ffmpeg does not get the daemon's LD_LIBRARY_PATH, which nix's wrapper
// points at the driver's libraries for NVML: one that ffmpeg loads instead
// of its own, here a libm.so.6 that is no library at all, would stop it
// before it starts.
func TestEncode_FFmpegRunsWithoutTheDaemonsLibraryPath(t *testing.T) {
	needFFmpeg(t)
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/libm.so.6", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LD_LIBRARY_PATH", dir)
	model := http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		rw.Write(tone(44100, 0.5))
	})
	srv := httptest.NewServer(encoder(44100, nil).Wrap(model))
	defer srv.Close()
	res, err := http.Post(srv.URL+Path, "application/json", strings.NewReader(ava))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(res.Body)
	res.Body.Close()
	os.Unsetenv("LD_LIBRARY_PATH")
	if seconds := decodedSeconds(t, got); math.Abs(seconds-0.5) > 0.1 {
		t.Errorf("the Opus plays %.3f s, want 0.5 s", seconds)
	}
}
