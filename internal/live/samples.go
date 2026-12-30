package live

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Sample is audio a speech request gives its model to go by, inline or as the
// path of a file on this host.
type Sample struct {
	Label string `json:"label"`
	// Text is what the client says the sample says.
	Text string `json:"text,omitempty"`
	// Error is why there is nothing to play.
	Error string `json:"error,omitempty"`

	audio *clip
}

// samples are the voice a speech request clones, its voice_ref, and the takes
// it goes on from, audio.cpp's options.previous_takes. They are read as the
// request arrives: a client may delete its files once it has the reply. limit
// is for all of a request's files together.
func samples(path, body string, limit int) []Sample {
	if !strings.HasSuffix(path, "/audio/speech") {
		return nil
	}
	var asked struct {
		VoiceRef      json.RawMessage `json:"voice_ref"`
		ReferenceText string          `json:"reference_text"`
		Options       struct {
			PreviousTakes string `json:"previous_takes"`
		} `json:"options"`
	}
	// A field of another type leaves the others read.
	var mistyped *json.UnmarshalTypeError
	if err := json.Unmarshal([]byte(body), &asked); err != nil && !errors.As(err, &mistyped) {
		return nil
	}
	var out []Sample
	add := func(label, text string, audio *clip, err error) {
		s := Sample{Label: label, Text: text, audio: audio}
		if audio != nil {
			limit -= len(audio.data)
		}
		if err != nil {
			s.Error = err.Error()
		}
		out = append(out, s)
	}
	var ref struct{ Type, Path, Data string }
	if len(asked.VoiceRef) > 0 && (json.Unmarshal(asked.VoiceRef, &ref.Path) == nil || json.Unmarshal(asked.VoiceRef, &ref) == nil) {
		var audio *clip
		var err error
		if ref.Type == "base64" {
			audio, err = inline(ref.Data)
		} else {
			audio, err = file(ref.Path, limit)
		}
		add("voice to clone", asked.ReferenceText, audio, err)
	}
	var takes []json.RawMessage
	json.Unmarshal([]byte(asked.Options.PreviousTakes), &takes)
	for _, take := range takes {
		var t struct {
			Text, Audio string
			AudioPath   string `json:"audio_path"`
		}
		if json.Unmarshal(take, &t) != nil {
			continue // text alone, which the model speaks itself
		}
		if t.AudioPath == "" {
			t.AudioPath = t.Audio
		}
		if t.AudioPath != "" {
			audio, err := file(t.AudioPath, limit)
			add("earlier take", t.Text, audio, err)
		}
	}
	return out
}

var errNotAudio = errors.New("not audio")

func inline(data string) (*clip, error) {
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return nil, err
	}
	if t := sniff(raw); t != "" {
		return &clip{data: raw, contentType: t}, nil
	}
	return nil, errNotAudio
}

// file reads the audio at a path a client named, up to limit. The daemon may
// read more than the client may, so nothing of a file that does not start as
// audio is kept.
func file(path string, limit int) (*clip, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("%s is relative to the model's server", path)
	}
	if limit <= 0 {
		return nil, errors.New("the samples before it took the room")
	}
	// O_NONBLOCK: opening a pipe would wait for its writer.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil {
		return nil, err
	} else if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)))
	if err != nil {
		return nil, err
	}
	if t := sniff(data); t != "" {
		return &clip{data: data, contentType: t}, nil
	}
	return nil, errNotAudio
}
