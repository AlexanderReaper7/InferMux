package live

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// clip is a body's audio. The bytes are only ever appended to, so a reader
// may keep a slice of them after the board's lock is released.
type clip struct {
	data []byte
	// contentType is what a browser is told, never a client's own words
	// unless they name an audio type.
	contentType string
	// rate is set for raw PCM, 16-bit mono, which needs a WAV header.
	rate int
	// events is whether data is server-sent events with the PCM in base64.
	events bool
}

func audio(contentType string) bool {
	t, _, err := mime.ParseMediaType(contentType)
	return err == nil && (strings.HasPrefix(t, "audio/") || t == "application/ogg")
}

func upload(contentType string) bool {
	t, _, err := mime.ParseMediaType(contentType)
	return err == nil && t == "multipart/form-data"
}

// sniff names the audio format data starts as, "" for none. An upload's part
// is often application/octet-stream or names no type.
func sniff(data []byte) string {
	at := func(i int, magic string) bool {
		return len(data) >= i+len(magic) && string(data[i:i+len(magic)]) == magic
	}
	switch {
	case at(0, "RIFF") && at(8, "WAVE"):
		return "audio/wav"
	case at(0, "OggS"):
		return "audio/ogg"
	case at(0, "fLaC"):
		return "audio/flac"
	case at(0, "ID3"):
		return "audio/mpeg"
	case at(0, "\x1aE\xdf\xa3"):
		return "audio/webm"
	case at(4, "ftypM4A"), at(4, "ftypmp4"), at(4, "ftypiso"):
		return "audio/mp4"
	case len(data) > 1 && data[0] == 0xff && data[1]&0xf6 == 0xf0:
		return "audio/aac"
	case len(data) > 1 && data[0] == 0xff && data[1]&0xe0 == 0xe0:
		return "audio/mpeg"
	}
	return ""
}

// typed is data as a clip, nil when it is not audio.
func typed(data []byte, contentType string) *clip {
	if t := sniff(data); t != "" {
		return &clip{data: data, contentType: t}
	}
	if len(data) > 0 && audio(contentType) {
		return &clip{data: data, contentType: contentType}
	}
	return nil
}

// requestAudio is the audio in a request's body, or in the first part of an
// upload that holds any. The body may be cut, and then so is its last part.
func requestAudio(body []byte, contentType string) *clip {
	if audio(contentType) {
		return typed(body, contentType)
	}
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil
	}
	parts := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	for {
		part, err := parts.NextPart()
		if err != nil {
			return nil
		}
		data, err := io.ReadAll(part)
		if c := typed(data, part.Header.Get("Content-Type")); c != nil {
			return c
		}
		if err != nil {
			return nil
		}
	}
}

// replyAudio is an empty clip for a reply that will be audio, nil for any
// other. rate is the model's PCM rate, 0 when it declares none: its raw PCM
// then has no known speed, and is not kept.
func replyAudio(path, contentType string, rate int) *clip {
	t, _, _ := mime.ParseMediaType(contentType)
	speech := strings.HasSuffix(path, "/audio/speech")
	switch {
	case t == "audio/pcm", speech && t == "application/octet-stream":
		if rate > 0 {
			return &clip{rate: rate}
		}
	case speech && t == "text/event-stream":
		if rate > 0 {
			return &clip{rate: rate, events: true}
		}
	case audio(contentType):
		return &clip{contentType: contentType}
	}
	return nil
}

// playable is the clip as a browser plays it.
func (c clip) playable() (data []byte, contentType string) {
	if c.rate == 0 {
		return c.data, c.contentType
	}
	pcm := c.data
	if c.events {
		pcm = deltas(c.data)
	}
	if len(pcm) == 0 {
		return nil, ""
	}
	return wav(pcm, c.rate), "audio/wav"
}

// deltas is the PCM in a speech stream's speech.audio.delta events.
func deltas(events []byte) []byte {
	var pcm []byte
	for line := range bytes.Lines(events) {
		data, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		var e struct{ Type, Audio string }
		if json.Unmarshal(data, &e) != nil || e.Type != "speech.audio.delta" {
			continue
		}
		if samples, err := base64.StdEncoding.DecodeString(e.Audio); err == nil {
			pcm = append(pcm, samples...)
		}
	}
	return pcm
}

// wav puts a header before 16-bit mono PCM.
func wav(pcm []byte, rate int) []byte {
	pcm = pcm[:len(pcm)&^1]
	le := binary.LittleEndian
	b := make([]byte, 0, 44+len(pcm))
	b = append(b, "RIFF"...)
	b = le.AppendUint32(b, uint32(36+len(pcm)))
	b = append(b, "WAVEfmt "...)
	b = le.AppendUint32(b, 16)
	b = le.AppendUint16(b, 1) // PCM
	b = le.AppendUint16(b, 1) // channels
	b = le.AppendUint32(b, uint32(rate))
	b = le.AppendUint32(b, uint32(2*rate))
	b = le.AppendUint16(b, 2)
	b = le.AppendUint16(b, 16)
	b = append(b, "data"...)
	b = le.AppendUint32(b, uint32(len(pcm)))
	return append(b, pcm...)
}

// clip is the audio held of a request: its "request" or "response" body, or
// with side "" its sample n.
func (b *Board) clip(id uint64, side string, n int) clip {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, list := range [][]*Entry{b.finished, b.running} {
		for _, e := range list {
			if e.ID != id {
				continue
			}
			var c *clip
			switch side {
			case "":
				if n >= 0 && n < len(e.Samples) {
					c = e.Samples[n].audio
				}
			case "request":
				c = e.asked
			case "response":
				c = e.answered
			}
			if c == nil {
				return clip{}
			}
			held := *c
			if held.events {
				// Kept as the reply's text, which the page can show raw.
				held.data = []byte(e.reply.String())
			}
			return held
		}
	}
	return clip{}
}

// AudioHandler answers GET /warden/live/{id}/{side} with that body's audio,
// and /warden/live/{id}/sample/{n} with a sample's, by ranges, so a player
// can seek. 404 is for a body that was no audio, was wiped, or has left the
// board.
func AudioHandler(b *Board) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseUint(r.PathValue("id"), 10, 64)
		n, err := strconv.Atoi(r.PathValue("n"))
		if err != nil {
			n = -1
		}
		data, contentType := b.clip(id, r.PathValue("side"), n).playable()
		if len(data) == 0 {
			http.Error(rw, "no audio held for this request", http.StatusNotFound)
			return
		}
		rw.Header().Set("Content-Type", contentType)
		rw.Header().Set("X-Content-Type-Options", "nosniff")
		// A wipe must not leave a copy in the browser's cache, and the IDs
		// start again with the daemon.
		rw.Header().Set("Cache-Control", "no-store")
		http.ServeContent(rw, r, "", time.Time{}, bytes.NewReader(data))
	})
}
