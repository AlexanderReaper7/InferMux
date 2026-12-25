package server

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"slices"
	"sort"

	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// InferMux: the warden's handle on this server's local models. A file of its
// own, so a merge from upstream never touches it and a rename upstream fails
// the build here rather than at run time.

// RunningModelStates is every local model that is not stopped, with its state.
func (s *Server) RunningModelStates() map[string]string {
	states := map[string]string{}
	for id, state := range s.local.RunningModels() {
		states[id] = string(state)
	}
	return states
}

// UnloadAllModels stops every local model and returns the ones that were
// running. It blocks until they have stopped.
func (s *Server) UnloadAllModels() []string {
	running := make([]string, 0)
	for id := range s.local.RunningModels() {
		running = append(running, id)
	}
	sort.Strings(running)
	if len(running) > 0 {
		s.local.Unload(0, running...)
	}
	return running
}

// UnloadModels stops those of ids that are running and returns them, sorted.
// It blocks until they have stopped. The warden's yield on one device stops
// that device's models only (0022).
func (s *Server) UnloadModels(ids []string) []string {
	running := s.local.RunningModels()
	stopped := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, ok := running[id]; ok {
			stopped = append(stopped, id)
		}
	}
	sort.Strings(stopped)
	if len(stopped) > 0 {
		s.local.Unload(0, stopped...)
	}
	return stopped
}

// QualifyModel is a model name as a key's allow list sees it (0006, 4): a
// local model or alias as its real ID with peer "", a peer's as its peer ID
// and the peer's model name. False for a name this server does not know.
func (s *Server) QualifyModel(name string) (peer, model string, ok bool) {
	if real, found := s.cfg.RealModelName(name); found {
		return "", real, true
	}
	if peerID, peerModel, found := s.cfg.ResolvePeerModel(name); found {
		return peerID, peerModel, true
	}
	return "", "", false
}

// UpstreamModel is the model an /upstream/<model>/... path names, as
// QualifyModel names it: a peer's model with its peer ID.
func (s *Server) UpstreamModel(path string) (peer, model string, ok bool) {
	search, _, _, found := swaputil.FindModelInPath(s.cfg, path)
	if !found {
		return "", "", false
	}
	return s.QualifyModel(search)
}

// ModelCommand is a local model's command, macros expanded, split as
// llama-swap runs it. internal/catalog derives the model's settings from it.
func (s *Server) ModelCommand(id string) ([]string, bool) {
	mc, ok := s.cfg.Models[id]
	if !ok {
		return nil, false
	}
	args, err := mc.SanitizedCommand()
	return args, err == nil
}

// PeerModel is a peer's model as /v1/models lists it: the peer's proxy URL and
// the peer's own name for the model. internal/catalog reads its facts there.
func (s *Server) PeerModel(name string) (proxy, model string, ok bool) {
	peerID, model, found := s.cfg.ResolvePeerModel(name)
	if !found {
		return "", "", false
	}
	return s.cfg.Peers[peerID].Proxy, model, true
}

// ModelRoutes is each path that dispatches by the model a request names, by
// how it names it: in a JSON body, in a form, or in a GET's query. Any of
// them can start a local model. The root's test of a hold walks them, so a
// route upstream adds is walked too (0024, 5).
func ModelRoutes() (postJSON, postForm, get []string) {
	return slices.Clone(modelPostJSONRoutes), slices.Clone(modelPostFormRoutes), slices.Clone(modelGetRoutes)
}

// ClearCaptures drops every request and reply body llama-swap has captured,
// and returns how many bytes they held. The activity log's rows stay; their
// has_capture reads false from then on (0031).
func (s *Server) ClearCaptures() int {
	if s.metrics == nil || s.metrics.captureCache == nil {
		return 0
	}
	n := s.metrics.captureCache.Size()
	s.metrics.captureCache.Clear()
	return n
}

// ReadBody reads r's whole body, up to the limit the model routes have, and
// puts it back. A longer one is llama-swap's own refusal of it; status is 0
// otherwise. A body that breaks off is left for the route to answer.
func ReadBody(w http.ResponseWriter, r *http.Request) (status int, message string) {
	if r.Body == nil {
		return 0, ""
	}
	refusal := bodyTooLarge()
	if r.ContentLength > maxRequestBodySize {
		return refusal.status, refusal.message
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodySize)
	body, err := io.ReadAll(r.Body)
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		return refusal.status, refusal.message
	case err == nil:
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	return 0, ""
}
