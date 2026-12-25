package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
)

// maxSmallJSON bounds a JSON body that names a few things.
const maxSmallJSON = 64 << 10

// decodeJSON reads a JSON request body of at most limit bytes into v. It
// answers the request and returns false when the body is too large or not JSON.
func decodeJSON(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(v)
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		http.Error(w, "The request is too large", http.StatusRequestEntityTooLarge)
	case err != nil:
		http.Error(w, "Invalid JSON body", http.StatusBadRequest)
	}
	return err == nil
}
