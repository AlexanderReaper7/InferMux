package main

import (
	"net/http"
	"slices"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/named"
	"github.com/mostlygeek/llama-swap/internal/server"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"github.com/mostlygeek/llama-swap/internal/warden"
)

// front is what a request passes before failover: the warden's guard and key
// check, then the one reading of the model it names, from at most as much
// body as llama-swap's own routes take (0006, 4). Every layer after it takes
// that name (internal/named). A request that names its model in its path has
// no body to look in and streams through at any size, as an upload to ComfyUI
// does, and the /warden/ routes read their own.
func front(w *warden.Warden, active func() *server.Server, next http.Handler) http.Handler {
	return w.Admit(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		model := ""
		if !isComfyUIPath(r) && !strings.HasPrefix(r.URL.Path, "/upstream/") && !strings.HasPrefix(r.URL.Path, "/warden/") {
			var status int
			var message string
			if model, status, message = active().RequestModel(rw, r); status != 0 {
				swaputil.SendResponse(rw, r, status, message)
				return
			}
		}
		next.ServeHTTP(rw, named.With(r, model))
	}))
}

// Dispatched is whether llama-swap sends r to a model although it is no
// inference to the warden: anything under /upstream/, and a GET of a route
// that takes the model from its query, when it names one.
func (a activeModels) Dispatched(r *http.Request) bool {
	if strings.HasPrefix(r.URL.Path, "/upstream/") {
		return true
	}
	_, _, get := server.ModelRoutes()
	if !slices.Contains(get, r.URL.Path) {
		return false
	}
	model, _ := swaputil.RequestedModel(r)
	return model != ""
}
