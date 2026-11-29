// Package apierr writes the gateway's error envelope, the same shape every
// service in ticketmesh returns:
//
//	{"error":{"code":"route_not_found","message":"...","request_id":"..."}}
package apierr

import (
	"encoding/json"
	"net/http"
)

type body struct {
	Error detail `json:"error"`
}

type detail struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"request_id,omitempty"`
}

// Write sends a JSON error with the request ID taken from the request.
func Write(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body{Error: detail{Code: code, Message: message, RequestID: r.Header.Get("X-Request-Id")}})
}
