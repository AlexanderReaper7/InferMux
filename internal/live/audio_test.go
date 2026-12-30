package live

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// form is an upload as a transcription client sends it, its file last.
func form(t *testing.T, fileType string, file []byte) (string, []byte) {
	t.Helper()
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	w.WriteField("model", "asr")
	part, err := w.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="file"; filename="recording"`},
		"Content-Type":        {fileType},
	})
	if err != nil {
		t.Fatal(err)
	}
	part.Write(file)
	w.Close()
	return w.FormDataContentType(), b.Bytes()
}

// send passes one request through the board to a model that answers reply.
func send(t *testing.T, b *Board, path, requestType string, body []byte, replyType string, reply ...[]byte) Entry {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", requestType)
	rec := httptest.NewRecorder()
	b.Wrap(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if got, _ := io.ReadAll(r.Body); !bytes.Equal(got, body) {
			t.Errorf("the model got %d bytes, want the %d sent", len(got), len(body))
		}
		rw.Header().Set("Content-Type", replyType)
		for _, p := range reply {
			rw.Write(p)
		}
	})).ServeHTTP(rec, req)
	if want := bytes.Join(reply, nil); !bytes.Equal(rec.Body.Bytes(), want) {
		t.Errorf("the client got %d bytes, want %d", rec.Body.Len(), len(want))
	}
	all := b.Snapshot()
	return all[len(all)-1]
}

// play asks the audio route, as the page's player does.
func play(b *Board, id uint64, side, byteRange string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	mux.Handle("GET /warden/live/{id}/{side}", AudioHandler(b))
	mux.Handle("GET /warden/live/{id}/sample/{n}", AudioHandler(b))
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/warden/live/%d/%s", id, side), nil)
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestLive_AnUploadsAudioAndAnAudioReplyPlay(t *testing.T) {
	b := board()
	asked, answered := wav(bytes.Repeat([]byte{1, 0}, 500), 16000), []byte("OggS and pages")
	// The part's type says nothing; the bytes do.
	contentType, body := form(t, "application/octet-stream", asked)
	e := send(t, b, "/v1/audio/transcriptions", contentType, body, "audio/ogg", answered[:5], answered[5:])
	if !e.RequestAudio || !e.ResponseAudio || e.RequestKept || e.ResponseKept || e.Request != "" || e.Response != "" {
		t.Fatalf("entry %+v", e)
	}
	rec := play(b, e.ID, "request", "")
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "audio/wav" || !bytes.Equal(rec.Body.Bytes(), asked) {
		t.Fatalf("request: %d %v, %d bytes", rec.Code, rec.Header(), rec.Body.Len())
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("headers %v", rec.Header())
	}
	if rec := play(b, e.ID, "response", "bytes=5-7"); rec.Code != 206 || rec.Body.String() != "and" {
		t.Fatalf("a range of the reply: %d %q", rec.Code, rec.Body)
	}
	for _, side := range []string{"other", "Request"} {
		if rec := play(b, e.ID, side, ""); rec.Code != 404 {
			t.Errorf("%s: %d, want 404", side, rec.Code)
		}
	}
	if rec := play(b, e.ID+1, "request", ""); rec.Code != 404 {
		t.Errorf("a request the board does not hold: %d, want 404", rec.Code)
	}

	b.Wipe()
	for _, side := range []string{"request", "response"} {
		if rec := play(b, e.ID, side, ""); rec.Code != 404 {
			t.Errorf("%s after a wipe: %d, want 404", side, rec.Code)
		}
	}
}

// An upload that is no audio is not kept, whatever type it claims for a page
// to load.
func TestLive_AnUploadThatIsNoAudioIsNotServed(t *testing.T) {
	b := board()
	contentType, body := form(t, "text/html", []byte("<script>alert(1)</script>"))
	e := send(t, b, "/v1/audio/transcriptions", contentType, body, "application/json", []byte(`{}`))
	if e.RequestAudio || e.RequestKept {
		t.Fatalf("entry %+v", e)
	}
	if rec := play(b, e.ID, "request", ""); rec.Code != 404 {
		t.Fatalf("%d %s, want 404", rec.Code, rec.Body)
	}
}

// Raw PCM carries no rate, as bytes or as a stream's events, so it plays only
// at the rate its model declares.
func TestLive_RawPCMPlaysAtTheModelsRate(t *testing.T) {
	pcm := []byte{1, 0, 2, 0, 3, 0}
	delta := func(p []byte) []byte {
		return []byte(`data: {"type":"speech.audio.delta","audio":"` + base64.StdEncoding.EncodeToString(p) + "\"}\n\n")
	}
	events := [][]byte{delta(pcm[:2]), delta(pcm[2:]), []byte("data: {\"type\":\"speech.audio.done\"}\n\ndata: [DONE]\n\n")}
	for _, c := range []struct {
		name, contentType string
		reply             [][]byte
	}{
		{"bytes", "application/octet-stream", [][]byte{pcm[:3], pcm[3:]}},
		{"events", "text/event-stream", events},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := board()
			b.Rate = func(model string) int {
				if model != "strix/qwen" {
					t.Errorf("rate asked for %q", model)
				}
				return 44100
			}
			e := send(t, b, "/v1/audio/speech", "application/json", []byte(`{}`), c.contentType, c.reply...)
			rec := play(b, e.ID, "response", "")
			if !e.ResponseAudio || rec.Code != 200 || rec.Header().Get("Content-Type") != "audio/wav" || !bytes.Equal(rec.Body.Bytes(), wav(pcm, 44100)) {
				t.Fatalf("audio %v, %d %x", e.ResponseAudio, rec.Code, rec.Body)
			}
			b.Rate = nil
			if e := send(t, b, "/v1/audio/speech", "application/json", []byte(`{}`), c.contentType, c.reply...); e.ResponseAudio {
				t.Fatal("PCM of no known rate is offered as audio")
			}
		})
	}
	// A chat stream of a model with a rate is text as before.
	b := board()
	b.Rate = func(string) int { return 44100 }
	if e := send(t, b, "/v1/chat/completions", "application/json", []byte(`{}`), "text/event-stream", events...); e.ResponseAudio || !e.ResponseKept {
		t.Fatalf("a chat stream: %+v", e)
	}
}

func TestLive_AudioPastTheLimitIsCut(t *testing.T) {
	b := board()
	b.Limit = 1000
	long := []byte("OggS" + strings.Repeat("x", 3000))
	contentType, body := form(t, "audio/ogg", long)
	e := send(t, b, "/v1/audio/transcriptions", contentType, body, "audio/ogg", long[:900], long[900:1800], long[1800:])
	if !e.RequestTruncated || !e.ResponseTruncated || e.ResponseBytes != int64(len(long)) {
		t.Fatalf("entry %+v", e)
	}
	if got := play(b, e.ID, "response", "").Body.Bytes(); !bytes.Equal(got, long[:1000]) {
		t.Fatalf("reply kept %d bytes, want the first 1000", len(got))
	}
	// What is left of the upload after its other parts' bytes.
	if got := play(b, e.ID, "request", "").Body.Bytes(); len(got) == 0 || len(got) >= 1000 || !bytes.HasPrefix(long, got) {
		t.Fatalf("request kept %d bytes, want a start of the file", len(got))
	}
}

func TestLive_AWAVHeaderNamesItsPCM(t *testing.T) {
	want := "RIFF\x28\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00" +
		"\x44\xac\x00\x00\x88\x58\x01\x00\x02\x00\x10\x00data\x04\x00\x00\x00abcd"
	// The odd byte is half a sample.
	if got := string(wav([]byte("abcde"), 44100)); got != want {
		t.Fatalf("%q, want %q", got, want)
	}
}

func TestLive_ASpeechRequestsSamplesPlay(t *testing.T) {
	dir := t.TempDir()
	sample, take := wav(bytes.Repeat([]byte{1, 0}, 500), 48000), wav(bytes.Repeat([]byte{2, 0}, 300), 44100)
	file := func(name string, data []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	b := board()
	ask := func(path string, body map[string]any) Entry {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		return send(t, b, path, "application/json", raw, "audio/ogg", []byte("OggS"))
	}
	ava, secret, pipe := file("ava.wav", sample), file("secret.wav", []byte("a key, not a voice")), filepath.Join(dir, "pipe.wav")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	// Audio in the pipe is for whoever reads it, and reading it would wait.
	writer, err := os.OpenFile(pipe, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	writer.Write(sample)
	inline := base64.StdEncoding.EncodeToString(sample)

	// As the client voice-data asks (2026-12-31): the voice inline, and the
	// take before in a file it deletes once it has the reply.
	before := file("before.wav", take)
	takes, _ := json.Marshal([]any{"text alone", map[string]string{"text": "I told them.", "audio_path": before}})
	e := ask("/v1/audio/speech", map[string]any{"voice_ref": map[string]string{"type": "base64", "data": inline}, "reference_text": "Another day.",
		"options": map[string]string{"text_chunk_size": "600", "previous_takes": string(takes)}})
	if err := os.Remove(before); err != nil {
		t.Fatal(err)
	}
	if len(e.Samples) != 2 || e.Samples[0].Text != "Another day." || e.Samples[1].Text != "I told them." {
		t.Fatalf("samples %+v", e.Samples)
	}
	for n, want := range [][]byte{sample, take} {
		if rec := play(b, e.ID, fmt.Sprintf("sample/%d", n), ""); rec.Code != 200 || rec.Header().Get("Content-Type") != "audio/wav" || !bytes.Equal(rec.Body.Bytes(), want) {
			t.Errorf("sample %d: %d %v, %d bytes, want %d", n, rec.Code, rec.Header(), rec.Body.Len(), len(want))
		}
	}
	for _, side := range []string{"sample/2", "sample/-1", "sample/x", "request"} {
		if rec := play(b, e.ID, side, ""); rec.Code != 404 {
			t.Errorf("%s: %d, want 404", side, rec.Code)
		}
	}
	b.Wipe()
	if held := b.Snapshot()[0]; held.Samples != nil || play(b, e.ID, "sample/0", "").Code != 404 {
		t.Errorf("after a wipe: %+v", held.Samples)
	}

	for name, ref := range map[string]any{"a path": map[string]string{"type": "path", "path": ava}, "a plain path": ava} {
		e := ask("/v1/audio/speech", map[string]any{"voice_ref": ref, "options": "not an object"})
		if rec := play(b, e.ID, "sample/0", ""); !bytes.Equal(rec.Body.Bytes(), sample) {
			t.Errorf("%s: %d, %d bytes", name, rec.Code, rec.Body.Len())
		}
	}
	for name, ref := range map[string]any{
		"a file that is no audio": secret,
		"base64 that is no audio": map[string]string{"type": "base64", "data": "aGVsbG8="},
		"a directory":             dir,
		"a pipe":                  pipe,
		"no such file":            dir + "/none.wav",
		"a relative path":         "ava.wav",
	} {
		e := ask("/v1/audio/speech", map[string]any{"voice_ref": ref})
		if len(e.Samples) != 1 || e.Samples[0].Error == "" || strings.Contains(e.Samples[0].Error, "a key") || play(b, e.ID, "sample/0", "").Code != 404 {
			t.Errorf("%s: %+v, want an error and nothing to play", name, e.Samples)
		}
	}
	if e := ask("/v1/chat/completions", map[string]any{"voice_ref": ava}); e.Samples != nil {
		t.Errorf("a chat: %+v", e.Samples)
	}
	b.Limit = 2000 // more than the request's own text
	long := file("long.wav", wav(make([]byte, 3000), 48000))
	if e := ask("/v1/audio/speech", map[string]any{"voice_ref": long}); play(b, e.ID, "sample/0", "").Body.Len() != 2000 {
		t.Error("a sample past the limit is not cut")
	}
	takes, _ = json.Marshal([]any{map[string]string{"audio_path": long}, map[string]string{"audio_path": long}})
	if e := ask("/v1/audio/speech", map[string]any{"options": map[string]string{"previous_takes": string(takes)}}); len(e.Samples) != 2 || e.Samples[0].Error != "" || e.Samples[1].Error == "" {
		t.Errorf("two samples past the limit together: %+v", e.Samples)
	}
}
