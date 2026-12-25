// Package named carries the model a request names, read from the request once
// at the front (0006, 4). Every layer of InferMux takes it from here, so none
// reads the body again or reads another name from it, and one that renames
// the model notes the new name. It imports nothing of llama-swap's, so the
// warden can use it.
package named

import (
	"context"
	"net/http"
)

type key struct{}

// With notes that r names model, "" for a request that names none.
func With(r *http.Request, model string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), key{}, model))
}

// Model is the model noted for r. ok is false when none was.
func Model(r *http.Request) (model string, ok bool) {
	model, ok = r.Context().Value(key{}).(string)
	return model, ok
}
