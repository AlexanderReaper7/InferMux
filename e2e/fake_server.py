"""A model server for the end-to-end run: answers like llama-server, slowly.

llama-swap starts it as a model's runtime (`${fake-server} --port N --model
X ...`) and checks /health. A chat completion streams `max_tokens` chunks,
`w0 `, `w1 `, ..., one every `FAKE_DELAY` seconds (0.1), so a test can act
while a reply is still being written, and ends with llama-server's `timings`.
Like llama-server's continue_final_message, a prefilled assistant message of
k words is continued from `wk `, which is what a job (0023) sends after a
pause. A transcription answers with the upload's size, and speech is two
seconds of silence at 24 kHz, PCM in server-sent events as audio.cpp streams
it. It never touches the GPU.
"""

import base64
import json
import os
import sys
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

DELAY = float(os.environ.get("FAKE_DELAY", "0.1"))


def arg(name, default=None):
    if name in sys.argv:
        return sys.argv[sys.argv.index(name) + 1]
    return default


PORT = int(arg("--port"))
MODEL = arg("--model", "")


def timings(n):
    """llama-server's account of a request, with fixed numbers a test can find."""
    return {"cache_n": 4, "prompt_n": 12, "prompt_ms": 30.0, "prompt_per_second": 400.0,
            "predicted_n": n, "predicted_ms": DELAY * 1000 * n, "predicted_per_second": 1 / DELAY}


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass

    def send_json(self, code, body):
        raw = json.dumps(body).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self):
        if self.path == "/health":
            self.send_json(200, {"status": "ok"})
        elif self.path == "/v1/models":
            self.send_json(200, {"data": [{"id": MODEL, "object": "model"}]})
        elif self.path == "/args":
            self.send_json(200, {"argv": sys.argv[1:]})
        else:
            self.send_json(404, {"error": "not found"})

    def do_POST(self):
        raw = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        if self.path == "/v1/audio/transcriptions":
            self.send_json(200, {"text": f"heard {len(raw)} bytes"})
            return
        if self.path == "/v1/audio/speech":
            half = base64.b64encode(bytes(2 * 24000)).decode()
            events = [{"type": "speech.audio.delta", "audio": half}] * 2 + [{"type": "speech.audio.done"}]
            reply = "".join(f"data: {json.dumps(e)}\n\n" for e in events).encode()
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Content-Length", str(len(reply)))
            self.end_headers()
            self.wfile.write(reply)
            return
        body = json.loads(raw or b"{}")
        n = int(body.get("max_tokens", 5))
        if not body.get("stream"):
            time.sleep(DELAY * n)
            self.send_json(200, {"choices": [{"message": {"role": "assistant", "content": "x" * n}}], "timings": timings(n)})
            return
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Transfer-Encoding", "chunked")
        self.end_headers()

        def chunk(data):
            raw = f"data: {data}\n\n".encode()
            self.wfile.write(f"{len(raw):x}\r\n".encode() + raw + b"\r\n")
            self.wfile.flush()

        start = 0
        messages = body.get("messages") or []
        if body.get("continue_final_message") and messages and messages[-1].get("role") == "assistant":
            start = len((messages[-1].get("content") or "").split())
        try:
            for i in range(start, start + n):
                chunk(json.dumps({"choices": [{"delta": {"content": f"w{i} "}}]}))
                time.sleep(DELAY)
            chunk(json.dumps({"choices": [{"delta": {}, "finish_reason": "stop"}], "timings": timings(n)}))
            chunk("[DONE]")
            self.wfile.write(b"0\r\n\r\n")
        except (BrokenPipeError, ConnectionResetError):
            pass


ThreadingHTTPServer(("127.0.0.1", PORT), Handler).serve_forever()
