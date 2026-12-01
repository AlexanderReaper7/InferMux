package placement

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/config"
)

func loadToday(t *testing.T) *Config {
	t.Helper()
	cfg, warnings, err := Load("testdata/today")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"Qwythos-9B-Claude-Mythos-5-1M-MTP-Q4_K_M: /srv/models/Qwythos-9B-Claude-Mythos-5-1M-MTP-Q4_K_M.gguf has no entry in files:, so a host without it cannot fetch it and nothing checks it",
	}
	if !reflect.DeepEqual(warnings, want) {
		t.Fatalf("warnings:\n%q\nwant\n%q", warnings, want)
	}
	return cfg
}

// The routes are today's failover.yaml, written in the new places: the CPU
// embedder was the peer strix/embed-cpu/Octen-Embedding-4B.Q8_0.
func TestTodayRoutes(t *testing.T) {
	cfg := loadToday(t)
	for _, host := range []string{"strix", "zbox"} {
		part, err := cfg.Derive(host)
		if err != nil {
			t.Fatal(err)
		}
		want := []Route{
			{Place: "zbox", Host: "zbox", Device: "gpu", MaxInflight: 1},
			{Place: "strix", Host: "strix", Device: "gpu", MaxInflight: 1, OnlyIfIdle: true},
			{Place: "strix/Octen-Embedding-4B.Q8_0@cpu", Host: "strix", Device: "cpu", BatchOnly: true},
		}
		if got := part.Routes["Octen-Embedding-4B.Q8_0"]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: routes %+v, want %+v", host, got, want)
		}
		if got := part.Routes["Qwen3.8-27B-MTP-Q4_K_M"]; len(got) != 1 || got[0].Place != "strix" {
			t.Errorf("%s: the 27B routes %+v, want strix through the group", host, got)
		}
	}
}

func TestTodayStrix(t *testing.T) {
	part, err := loadToday(t).Derive("strix")
	if err != nil {
		t.Fatal(err)
	}
	wantLocal := map[string]Local{
		"Octen-Embedding-4B.Q8_0":                  {Model: "Octen-Embedding-4B.Q8_0", Devices: []string{"gpu"}, Files: []string{"/srv/models/embed/Octen-Embedding-4B.Q8_0.gguf"}},
		"Octen-Embedding-4B.Q8_0@cpu":              {Model: "Octen-Embedding-4B.Q8_0", Devices: []string{"cpu"}, Files: []string{"/srv/models/embed/Octen-Embedding-4B.Q8_0.gguf"}},
		"Qwen3.8-27B-MTP-Q4_K_M":                   {Model: "Qwen3.8-27B-MTP-Q4_K_M", Devices: []string{"gpu", "cpu"}, Files: []string{"/srv/models/Qwen3.8-27B-MTP-Q4_K_M.gguf", "/srv/models/mmproj/Qwen3.8-27B-mmproj-BF16.gguf"}},
		"Qwythos-9B-Claude-Mythos-5-1M-MTP-Q4_K_M": {Model: "Qwythos-9B-Claude-Mythos-5-1M-MTP-Q4_K_M", Devices: []string{"gpu", "cpu"}},
		"jina-reranker-v3.5":                       {Model: "jina-reranker-v3.5", Devices: []string{"gpu"}},
	}
	if !reflect.DeepEqual(part.Local, wantLocal) {
		t.Errorf("local %+v", part.Local)
	}
	if !reflect.DeepEqual(part.Remotes, map[string]string{"zbox": "https://zbox.java-tint.ts.net:5001"}) {
		t.Errorf("remotes %v", part.Remotes)
	}
	ls := loadLlamaSwap(t, part)
	if len(ls.Models) != 5 {
		t.Fatalf("llama-swap has %d models", len(ls.Models))
	}
	gpu := ls.Models["Octen-Embedding-4B.Q8_0"]
	if !slices.Contains(gpu.Env, "CUDA_VISIBLE_DEVICES=0") || gpu.Unlisted {
		t.Errorf("the GPU embedder: env %v, unlisted %v", gpu.Env, gpu.Unlisted)
	}
	cpu := ls.Models["Octen-Embedding-4B.Q8_0@cpu"]
	if !slices.Contains(cpu.Env, "CUDA_VISIBLE_DEVICES=") || !cpu.Unlisted {
		t.Errorf("the CPU embedder: env %v, unlisted %v", cpu.Env, cpu.Unlisted)
	}
	args, err := config.SanitizeCommand(cpu.Cmd)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "--n-gpu-layers") || !strings.HasSuffix(joined, "--device none -ngl 0") {
		t.Errorf("the CPU embedder's command: %s", joined)
	}
	if !strings.Contains(joined, "--port 5") {
		t.Errorf("the port macro did not survive: %s", joined)
	}
	rerank := ls.Models["jina-reranker-v3.5"]
	if !rerank.Capabilities.Reranker {
		t.Error("the reranker lost its capability")
	}
	// The GPU swaps, and neither device stops the other's models (0029).
	if ls.Routing.Router.Use != "matrix" {
		t.Errorf("router %q", ls.Routing.Router.Use)
	}
	if got := evicts(ls, "Qwen3.8-27B-MTP-Q4_K_M", "jina-reranker-v3.5", "Octen-Embedding-4B.Q8_0@cpu"); !slices.Equal(got, []string{"jina-reranker-v3.5"}) {
		t.Errorf("a chat model's start stopped %v", got)
	}
	if got := evicts(ls, "Octen-Embedding-4B.Q8_0@cpu", "Qwen3.8-27B-MTP-Q4_K_M"); len(got) != 0 {
		t.Errorf("the CPU embedder's start stopped %v", got)
	}
	if p, ok := ls.Peers["openrouter"]; !ok || p.ApiKey != "sk-test" || len(p.Models) != 2 {
		t.Errorf("peers %+v", ls.Peers)
	}
}

func TestTodayZbox(t *testing.T) {
	part, err := loadToday(t).Derive("zbox")
	if err != nil {
		t.Fatal(err)
	}
	ls := loadLlamaSwap(t, part)
	if len(ls.Models) != 2 {
		t.Fatalf("zbox runs %v", part.Local)
	}
	if ls.Models["Octen-Embedding-4B.Q8_0"].UnloadAfter != 0 {
		t.Errorf("the placement's ttl 0 did not apply")
	}
	immich := ls.Models["immich-ml"]
	if immich.CheckEndpoint != "/ping" || !immich.Unlisted || !slices.Equal(immich.Env, []string{"IMMICH_HOST=127.0.0.1", "CUDA_VISIBLE_DEVICES=0"}) {
		t.Errorf("immich-ml %+v", immich)
	}
	// Under the matrix the embedder and immich-ml take turns on the GPU, as
	// they did as one exclusive group (0006, 11; 0029).
	if ls.Routing.Router.Use != "matrix" {
		t.Fatalf("router %q", ls.Routing.Router.Use)
	}
	if got := evicts(ls, "immich-ml", "Octen-Embedding-4B.Q8_0"); !slices.Equal(got, []string{"Octen-Embedding-4B.Q8_0"}) {
		t.Errorf("immich-ml beside the embedder stopped %v", got)
	}
	if got := evicts(ls, "Octen-Embedding-4B.Q8_0", "immich-ml"); !slices.Equal(got, []string{"immich-ml"}) {
		t.Errorf("the embedder beside immich-ml stopped %v", got)
	}
}

// loadLlamaSwap runs the part through llama-swap's own loader, with the
// macros Nix gives each host.
func loadLlamaSwap(t *testing.T, part *Part) config.Config {
	t.Helper()
	dir := t.TempDir()
	settings := filepath.Join(dir, "settings.yaml")
	if err := os.WriteFile(settings, []byte("macros:\n  llama-server: /bin/llama-server\n  semsearch-rerank: /bin/rerank\n  immich-ml: /bin/immich-ml\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	derived := filepath.Join(dir, "derived")
	if err := os.Mkdir(derived, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(derived, "infermux.yaml"), part.LlamaSwap, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENROUTER_API_KEY", "sk-test")
	cfg, err := config.LoadConfigSources(settings, derived)
	if err != nil {
		t.Fatalf("llama-swap refused the part: %v\n%s", err, part.LlamaSwap)
	}
	return cfg
}

func TestFlags(t *testing.T) {
	a := splitCmd("${llama-server}\n  --port ${PORT}\n  --ctx-size 65536\n  --temp -1\n  --no-mmproj-offload\n  --ctx-size 4096\n")
	if a.value("--ctx-size") != "4096" || a.value("--temp") != "-1" || !a.has("--no-mmproj-offload") {
		t.Fatalf("split %+v", a)
	}
	a = applyFlags(a, []Flag{
		{Name: "--ctx-size", Values: []string{"32768"}, Present: true},
		{Name: "--no-mmproj-offload"},
		{Name: "--jinja", Present: true},
	})
	want := "${llama-server}\n  --port ${PORT}\n  --ctx-size 32768\n  --temp -1\n  --jinja"
	if got := a.render(); got != want {
		t.Errorf("render\n%s\nwant\n%s", got, want)
	}
	if q := quote("it's here"); q != `'it'\''s here'` {
		t.Errorf("quote %s", q)
	}
}

func TestInstance(t *testing.T) {
	places := []Place{{Place: "zbox/gpu"}, {Place: "strix/gpu"}, {Place: "strix/cpu"}}
	for _, c := range []struct{ host, device, want string }{
		{"zbox", "gpu", "m"},
		{"strix", "gpu", "m"},
		{"strix", "cpu", "m@cpu"},
	} {
		if got := Instance("m", places, c.host, c.device); got != c.want {
			t.Errorf("%s/%s: %s, want %s", c.host, c.device, got, c.want)
		}
	}
}

// files is a bundle in memory: the main file and models by name.
func files(main string, models map[string]string) map[string][]byte {
	out := map[string][]byte{MainFile: []byte(main)}
	for name, body := range models {
		out["models/"+name+".yaml"] = []byte(body)
	}
	return out
}

const hosts = `
hosts:
  a:
    url: https://a
    devices:
      gpu: {kind: gpu}
      cpu: {kind: cpu}
  b:
    url: https://b
    devices:
      gpu: {kind: gpu, index: 1}
`

func TestRefused(t *testing.T) {
	model := map[string]string{"m": "cmd: run --model /x.gguf\n", "n": "cmd: run\n"}
	for _, c := range []struct {
		name, main string
		models     map[string]string
		want       string
	}{
		{"unknown key", hosts + "balanse: {}\n", model, "field balanse not found"},
		{"unknown device", hosts + "balance: {m: [a/tpu]}\n", model, `a has no device "tpu"`},
		{"unknown host", hosts + "balance: {m: [c/gpu]}\n", model, "c is not a host"},
		{"placed twice", hosts + "balance: {m: [a/gpu]}\nfailover: {m: [a/gpu]}\n", model, "m is placed on a/gpu twice"},
		{"two groups", hosts + "groups: {g1: [m], g2: [m]}\nbalance: {g1: [a/gpu], g2: [b/gpu]}\n", model, "both group g1 and group g2"},
		{"group named as a model", hosts + "groups: {m: [n]}\n", model, "group m has a model's name"},
		{"not a model", hosts + "balance: {x: [a/gpu]}\n", model, "x is not a model or a group"},
		{"occupies itself", hosts + "balance: {m: [{place: a/gpu, occupies: [gpu]}]}\n", model, "occupies names its own device"},
		{"cpu index", "hosts: {a: {devices: {cpu: {kind: cpu, index: 0}}}}\n", model, "a cpu has no index"},
		{"bad kind", "hosts: {a: {devices: {x: {kind: tpu}}}}\n", model, "kind is gpu or cpu"},
		{"no url", hosts + "  c: {devices: {}}\n", model, "host c: url is needed"},
		{"llama-swap file", hosts, map[string]string{"m": "models:\n  m: {cmd: x}\n"}, "this is a llama-swap file"},
		{"no cmd", hosts, map[string]string{"m": "ttl: 3\n"}, "cmd is missing"},
		{"bad hash", hosts, map[string]string{"m": "cmd: x\nfiles: {/x.gguf: {sha256: abc}}\n"}, "sha256 must be 64"},
		{"no VRAM", hosts, map[string]string{"m": "cmd: x\nvram_mb: 0\n"}, "vram_mb is the VRAM the model holds once serving"},
		{"VRAM in GB", hosts, map[string]string{"m": "cmd: x\nvram_mb: 3.1\n"}, "vram_mb is the VRAM the model holds once serving"},
		{"rate in kHz", hosts, map[string]string{"m": "cmd: x\nspeech_sample_rate: 44.1\n"}, "speech_sample_rate is the rate of the raw PCM"},
		{"no rate", hosts, map[string]string{"m": "cmd: x\nspeech_sample_rate: 0\n"}, "speech_sample_rate is the rate of the raw PCM"},
		{"rate as text", hosts, map[string]string{"m": "cmd: x\nspeech_sample_rate: \"44100\"\n"}, "speech_sample_rate is the rate of the raw PCM"},
		{"one path, two files", hosts, map[string]string{"m": "cmd: x\nfiles: {/x.gguf: {sha256: " + strings.Repeat("a", 64) + "}}\n", "n": "cmd: x\nfiles: {/x.gguf: {sha256: " + strings.Repeat("b", 64) + "}}\n"}, "m and n name /x.gguf differently"},
		{"flag", hosts + "balance: {m: [{place: a/gpu, flags: {ctx: 3}}]}\n", model, `"ctx" is not a flag`},
		{"place setting", hosts + "balance: {m: [{place: a/gpu, weight: 3}]}\n", model, `unknown place setting "weight"`},
	} {
		_, _, err := Parse(files(c.main, c.models))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

func TestOwnEntryReplacesGroup(t *testing.T) {
	cfg, warnings, err := Parse(files(hosts+`
groups: {g: [m, n]}
balance:
  g: [a/gpu]
  m: [b/gpu]
failover:
  g: [a/cpu]
`, map[string]string{"m": "cmd: x\n", "n": "cmd: y\n"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Errorf("warnings %q", warnings)
	}
	b, f, _ := cfg.Lanes("m")
	if len(b) != 1 || b[0].Place != "b/gpu" || len(f) != 1 || f[0].Place != "a/cpu" {
		t.Errorf("m: balance %+v failover %+v", b, f)
	}
	b, _, _ = cfg.Lanes("n")
	if len(b) != 1 || b[0].Place != "a/gpu" {
		t.Errorf("n: balance %+v", b)
	}
}

func TestWarnings(t *testing.T) {
	_, warnings, err := Parse(files(hosts+`
balance:
  fit: [a/gpu]
  partial: [{place: a/gpu, flags: {-ngl: 20}}]
  declared: [{place: a/gpu, occupies: [cpu]}]
failover:
  lonely: [b/gpu]
`, map[string]string{
		"fit":      "cmd: run --fit on\n",
		"partial":  "cmd: run -ngl 99\n",
		"declared": "cmd: run --cpu-moe\n",
		"lonely":   "cmd: run\n",
		"nowhere":  "cmd: run\n",
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"fit on a/gpu: --fit on puts the layers that do not fit on CPU threads; add the host's CPU device to occupies so a busy CPU refuses its batch work",
		"lonely has failover places and no balance place, so it is never tried first anywhere",
		"nowhere is placed nowhere, so no host runs it",
		"partial on a/gpu: -ngl 20 leaves layers on the CPU; add the host's CPU device to occupies so a busy CPU refuses its batch work",
	}
	if !reflect.DeepEqual(warnings, want) {
		t.Errorf("warnings\n%q\nwant\n%q", warnings, want)
	}
}

func TestEnvMayNotPickTheCard(t *testing.T) {
	cfg, _, err := Parse(files(hosts+"balance: {m: [a/gpu]}\n", map[string]string{"m": "cmd: x\nenv: [CUDA_VISIBLE_DEVICES=1]\n"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Derive("a"); err == nil || !strings.Contains(err.Error(), "which the device decides") {
		t.Errorf("derive: %v", err)
	}
	if _, err := cfg.Derive("b"); err != nil {
		t.Errorf("b runs no copy of m: %v", err)
	}
	if _, err := cfg.DeriveAll(); err == nil || !strings.HasPrefix(err.Error(), "a: ") {
		t.Errorf("derive all: %v", err)
	}
}

// A CPU device replaces the flags that put layers on a card, and leaves a
// command without them, such as dikt-server with its GGUF, to the environment.
func TestCPUReplacesOnlyLayerFlags(t *testing.T) {
	cfg, _, err := Parse(files(hosts+"balance: {l: [a/cpu], s: [a/cpu]}\n", map[string]string{
		"l": "cmd: llama --port ${PORT} --model /l.gguf -ngl 99 -dev CUDA0\n",
		"s": "cmd: speech --model /s.gguf --port ${PORT}\n",
	}))
	if err != nil {
		t.Fatal(err)
	}
	part, err := cfg.Derive("a")
	if err != nil {
		t.Fatal(err)
	}
	ls := loadLlamaSwap(t, part)
	cmd := func(name string) string {
		args, err := config.SanitizeCommand(ls.Models[name].Cmd)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(ls.Models[name].Env, "CUDA_VISIBLE_DEVICES=") {
			t.Errorf("%s: env %v", name, ls.Models[name].Env)
		}
		return strings.Join(args, " ")
	}
	if got := cmd("l"); !strings.HasPrefix(got, "llama --port ") || !strings.HasSuffix(got, " --model /l.gguf --device none -ngl 0") {
		t.Errorf("llama.cpp: %s", got)
	}
	if got := cmd("s"); !strings.HasPrefix(got, "speech --model /s.gguf --port ") || strings.Contains(got, "-ngl") || strings.Contains(got, "--device") {
		t.Errorf("speech: %s", got)
	}
}

func TestGPUIndexAndUnknownHost(t *testing.T) {
	cfg, _, err := Parse(files(hosts+"balance: {m: [b/gpu]}\n", map[string]string{"m": "cmd: x\n"}))
	if err != nil {
		t.Fatal(err)
	}
	part, err := cfg.Derive("b")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(part.LlamaSwap), "CUDA_VISIBLE_DEVICES=1") {
		t.Errorf("index 1:\n%s", part.LlamaSwap)
	}
	part, err = cfg.Derive("elsewhere")
	if err != nil {
		t.Fatal(err)
	}
	if len(part.Local) != 0 || len(part.Remotes) != 2 || part.Routes["m"][0].Place != "b" {
		t.Errorf("a host the config does not list: %+v", part)
	}
}

// With a runner, a CPU device's command is handed to it, flags and all; a
// GPU device's is not.
func TestCPURunner(t *testing.T) {
	cfg := loadToday(t)
	plain, err := cfg.Derive("strix")
	if err != nil {
		t.Fatal(err)
	}
	runner := []string{"/bin/infermux-cpu", "run", "-socket", "/run/a b/socket", "--"}
	part, err := cfg.DeriveFor("strix", Options{CPURunner: runner})
	if err != nil {
		t.Fatal(err)
	}
	before, after := loadLlamaSwap(t, plain), loadLlamaSwap(t, part)
	for name, m := range after.Models {
		got, err := config.SanitizeCommand(m.Cmd)
		if err != nil {
			t.Fatal(err)
		}
		want, _ := config.SanitizeCommand(before.Models[name].Cmd)
		if part.Local[name].Devices[0] == "cpu" {
			want = append(slices.Clone(runner), want...)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s:\n got %q\nwant %q", name, got, want)
		}
	}
}

// A host knows the files of the models it runs, to fetch them, and every
// model's, to serve them.
func TestFiles(t *testing.T) {
	sum := strings.Repeat("a", 64)
	cfg, _, err := Parse(files(hosts+"balance: {m: [a/gpu], n: [b/gpu]}\n", map[string]string{
		"m": "cmd: run --model /m.gguf\nfiles: {/m.gguf: {sha256: " + sum + ", hf: org/repo/m.gguf}, /m-mmproj.gguf: {sha256: " + sum + "}}\n",
		"n": "cmd: run --model /m.gguf\nfiles: {/m.gguf: {sha256: " + sum + ", hf: org/repo/m.gguf}}\n",
	}))
	if err != nil {
		t.Fatal(err)
	}
	part, err := cfg.Derive("b")
	if err != nil {
		t.Fatal(err)
	}
	if got := part.Local["n"].Files; !slices.Equal(got, []string{"/m.gguf"}) {
		t.Errorf("n's files: %q", got)
	}
	want := map[string]File{"/m.gguf": {SHA256: sum, HF: "org/repo/m.gguf"}, "/m-mmproj.gguf": {SHA256: sum}}
	if !reflect.DeepEqual(part.Files, want) {
		t.Errorf("the config's files: %+v", part.Files)
	}
	if part, _ := cfg.Derive("a"); !slices.Equal(part.Local["m"].Files, []string{"/m-mmproj.gguf", "/m.gguf"}) {
		t.Errorf("m's files: %q", part.Local["m"].Files)
	}
}

// vram_mb is InferMux's, not llama-swap's: each instance here carries it,
// the entry llama-swap loads does not, and a model with no GPU place is
// warned about, since only a start on a GPU reads it (the user's decision
// 17 of 2026-10-15).
func TestVRAMNeed(t *testing.T) {
	cfg, warnings, err := Parse(files(hosts+"balance: {m: [a/gpu, a/cpu], n: [a/cpu], o: [{place: a/cpu, occupies: [gpu]}]}\n", map[string]string{
		"m": "cmd: run\nvram_mb: 3100\n",
		"n": "cmd: run\nvram_mb: 500\n",
		"o": "cmd: run\nvram_mb: 500\n",
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"n: vram_mb is checked only at a start on a GPU, and no place of it is on one"}
	if !reflect.DeepEqual(warnings, want) {
		t.Errorf("warnings\n%q\nwant\n%q", warnings, want)
	}
	part, err := cfg.Derive("a")
	if err != nil {
		t.Fatal(err)
	}
	for instance, need := range map[string]int{"m": 3100, "m@cpu": 3100, "n": 500} {
		if got := part.Local[instance].VRAMMB; got != need {
			t.Errorf("%s: %d, want %d", instance, got, need)
		}
	}
	if strings.Contains(string(part.LlamaSwap), "vram_mb") {
		t.Errorf("llama-swap's entry has vram_mb:\n%s", part.LlamaSwap)
	}
}

// speech_sample_rate is InferMux's, like vram_mb: each instance of the model
// carries it, its failover place's included, and llama-swap's entry does
// not (0033).
func TestSpeechSampleRate(t *testing.T) {
	cfg, _, err := Parse(files(hosts+"balance: {m: [a/gpu]}\nfailover: {m: [a/cpu]}\n", map[string]string{
		"m": "cmd: run\nspeech_sample_rate: 44100\n",
		"n": "cmd: run\n",
	}))
	if err != nil {
		t.Fatal(err)
	}
	part, err := cfg.Derive("a")
	if err != nil {
		t.Fatal(err)
	}
	for instance, rate := range map[string]int{"m": 44100, "m@cpu": 44100} {
		if got := part.Local[instance].SpeechSampleRate; got != rate {
			t.Errorf("%s: %d, want %d", instance, got, rate)
		}
	}
	if strings.Contains(string(part.LlamaSwap), "speech_sample_rate") {
		t.Errorf("llama-swap's entry has speech_sample_rate:\n%s", part.LlamaSwap)
	}
}
