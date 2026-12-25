package main

import (
	"net/http"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/server"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"github.com/mostlygeek/llama-swap/internal/warden"
)

// front is what a request passes before failover, which holds its whole body
// to find the model and to send it again: the warden's guard and key check,
// then llama-swap's limit on a body (0006, 4). A request that names its model
// in its path has no body to look in and streams through at any size, as an
// upload to ComfyUI does, and the /warden/ routes read their own.
func front(w *warden.Warden, next http.Handler) http.Handler {
	return w.Admit(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if !isComfyUIPath(r) && !strings.HasPrefix(r.URL.Path, "/upstream/") && !strings.HasPrefix(r.URL.Path, "/warden/") {
			if status, message := server.ReadBody(rw, r); status != 0 {
				swaputil.SendResponse(rw, r, status, message)
				return
			}
		}
		next.ServeHTTP(rw, r)
	}))
}
