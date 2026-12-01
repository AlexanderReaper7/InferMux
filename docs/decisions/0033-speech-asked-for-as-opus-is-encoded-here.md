# 0033. Speech asked for as Opus is encoded by the host that runs its model

- Date: 2026-12-01
- Status: accepted; built and tested 2026-12-01 against a fake model server, not deployed (Verification, below)
- Rule: A `POST /v1/audio/speech` whose body says `"response_format": "opus"`, for a model this host runs, is answered as Ogg Opus (`audio/ogg`), encoded by ffmpeg from the model's own audio. A model whose file declares `speech_sample_rate` is asked for raw PCM streamed (`"response_format": "pcm", "stream_format": "audio"`) and the client gets pages as the model speaks; any other is asked for a WAV and the client gets it encoded whole. Every other field goes to the model as the client sent it, and an answer other than 200 passes through as the model wrote it.
- Amends [0018](0018-streams-pass-through-and-a-session-is-interactive-while-data-moves.md): its first decision, that InferMux does not translate between protocols, keeps for every stream but this one reply, which a client asks InferMux to encode.
- Keeps [0016](0016-a-model-fails-over-between-places.md) (a 502, 503 or 504 from a place fails over: the model's refusal reaches the failover handler unchanged) and [0028](0028-a-start-on-the-gpu-needs-room-on-the-card.md)'s `gpu_no_room`, which passes through the same way.

## Context

audio.cpp's server, which runs Drama 3 (nixcfg's `models/drama-3.yaml`), writes speech as it makes it only as raw PCM: `stream_format` `sse` or `audio`, `response_format` `pcm` and nothing else. The PCM carries no sample rate. Its non-streaming answer is a WAV. Neither is what a client that stores or plays narration wants: a minute of Drama 3's 44,100 Hz mono is 5.3 MB as PCM and about 0.5 MB as Opus at 64 kb/s.

Episteme narrates articles and wanted Ava's voice (the voice director's clone, nixcfg `home/alexander/voice-director.toml`) from Drama 3, played as it is made and stored as Opus, as it does with Fish Audio's. The agent first put the encoding in Episteme. The user, 2026-12-01: "the opus encoding should belong in infermux instead. so we can reuse it".

## Decision

1. **The format is the client's to ask for, in OpenAI's field.** `response_format: "opus"` is OpenAI's speech API's own value for Opus in Ogg. Nothing else changes a speech request, so a client that asks for `wav` or `pcm` gets the model's answer byte for byte, as before.
2. **The host that runs the model encodes.** The encoder sits next to llama-swap, under the remote router (`infermux.go`, `speech.Encoder` around `failover.Mark`). A request for another host's model reaches that host with `response_format: "opus"` and is encoded there, where the model file is. Failover's second place is encoded by whichever host runs it.
3. **A model that streams declares its PCM's rate.** `speech_sample_rate` in the model file is the rate in Hz of the raw PCM the model streams, and declaring it says the model streams: an audio.cpp server with `--mode streaming`. It is InferMux's key, read and removed before llama-swap sees the entry, as `vram_mb` is (0028), and every instance of the model carries it, `drama-3@cpu` as much as `drama-3`. A model without it is asked for a WAV, whose header carries its rate, so Opus works for any speech model, Kokoro included, only not as it speaks. Declaring it on a model that does not stream fails every Opus request to it: audio.cpp answers "speech streaming requires a model configured with mode=streaming".
4. **ffmpeg encodes, as a child of the daemon.** `ffmpeg -nostdin -hide_banner -loglevel error -f s16le -ar <rate> -ac 1 -i pipe:0 -c:a libopus -b:a 64k -f ogg -page_duration 100000 -flush_packets 1 pipe:1` (the WAV path reads `-f wav` instead of the raw input's three options). Ogg pages of at most 100 ms, each written to the pipe as it is made, are what let the client hear the first second while the model still speaks; with ffmpeg's defaults, pages of a second and its 32 KB output buffer, the test's 1.5 s of speech never reached the client before the model's next part (Verification). The package wraps the daemon with nixpkgs' `ffmpeg-headless` on `PATH`, which has libopus. ffmpeg runs without `LD_LIBRARY_PATH`: the same wrapper points it at the driver's libraries for NVML, and a library there built against another glibc would stop ffmpeg before it starts.
5. **A failure says where it happened.** No ffmpeg, or one that cannot start, answers 502 with the reason and cancels the model's request. Once the 200 has gone out, an ffmpeg that ends while the model still speaks cancels the model's request and ends the stream, logged with what ffmpeg wrote to stderr; a client that goes away cancels the model's request and ffmpeg with it.
6. **Opus only.** Another of OpenAI's formats, `mp3`, `aac` or `flac`, would be one more ffmpeg argument list. Nothing here asks for one.

Why this is not the translation 0018 rejected: 0018 kept InferMux out of each backend's streaming protocol, a codec per backend to keep in step with releases nobody here controls. This reads no backend's protocol. Its input is plain PCM or a WAV, which every speech server here writes, its output is one format a client named, and it runs only when a client asks for it. WebSocket frames still pass through as they came.

## Out

- **Translating the SSE form** (`stream_format: "sse"` with base64 PCM in `speech.audio.delta` events). A client that wants events asks the model for them and gets them unchanged.
- **Audio filters**, such as the voice director's de-esser for Ava (`deesser=i=0.35`). They belong to a voice, not a model, and the director applies its own.
- **A rate read from the model's answer.** audio.cpp's raw PCM stream carries none, and asking the model what it is would be a request per speech request.

## Verification

Tested 2026-12-01, `internal/speech/opus_test.go` and `infermux_speech_test.go`, with nixpkgs' ffmpeg-headless 9.0.1 from the dev shell:

- A fake model writing 1.5 s of 44,100 Hz PCM in pieces of 0.1 s and holding its second 1.5 s until the client has heard a second: the client read 12,368 bytes of Ogg that decoded to 1.29 s before the model went on, and the whole answer decoded to 3.0 s. The model was asked for `pcm` and `audio` with `stream` dropped and every other field as sent.
- A model with no rate was asked for `wav` with no `stream` or `stream_format`, and its 2 s WAV came back as 2 s of Opus.
- A 503, 500, 400 and 404 with `Retry-After` and an `X-InferMux-` header came back unchanged, with ffmpeg set to a path that does not exist.
- A non-opus request, another host's model, a body that is not JSON, another path, `/upstream/` and a GET each reached the model byte for byte.
- No ffmpeg answered 502 and cancelled the model's request; an ffmpeg that exits at once (`false`) cancelled it; a client gone mid-speech cancelled it and the handler returned; `LD_LIBRARY_PATH` pointing at a `libm.so.6` that is no library did not reach ffmpeg.
- Through `startWarden` with a signed config, `tts` with `speech_sample_rate: 24000` and `plain` without: `tts` was asked for streamed PCM, `plain` for a WAV, and both came back as 1.0 s of Opus.

Each of these mutations failed them: the page and flush options dropped, pages written without a flush, every status encoded, an early ffmpeg end not cancelling, a missing ffmpeg not cancelling, `stream` passed on, `LD_LIBRARY_PATH` passed on, the encoder left out of `startWarden`, and the rates not stored on activation.

Not seen: Drama 3 or Kokoro answering through it, a client playing the pages as they come, and the daemon's own ffmpeg under its systemd sandbox.
