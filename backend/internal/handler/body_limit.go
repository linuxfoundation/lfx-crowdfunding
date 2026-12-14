// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package handler

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain"
)

// MaxRequestBodyBytes is the largest request body the API reads. The largest
// legitimate body is an announcement, whose message Self Serve allows up to
// 100,000 characters. Keep heimdall.maxBodySize in the chart equal to it: the
// gateway refuses anything larger before it gets here.
const MaxRequestBodyBytes = 1 << 20 // 1 MiB

// LimitRequestBody caps every request body at n bytes. A request that declares
// a larger Content-Length gets a 413 before anything is read; one with no
// declared length is cut off at n while it is read (see decodeJSON).
func LimitRequestBody(n int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.ContentLength > n {
				w.Header().Set("Connection", "close")
				bodyTooLarge(w)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, n)
			next.ServeHTTP(w, r)
		})
	}
}

func bodyTooLarge(w http.ResponseWriter) {
	JSON(w, http.StatusRequestEntityTooLarge, errorBody{Error: "request body too large"})
}

// decodeJSON decodes the request body into v. On failure it writes the error
// response and returns false: 413 when the body ran over the LimitRequestBody
// cap, otherwise 400 with invalid (domain.ErrInvalidInput when nil).
func decodeJSON(w http.ResponseWriter, r *http.Request, v any, invalid error) bool {
	err := json.NewDecoder(r.Body).Decode(v)
	if err == nil {
		return true
	}
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		bodyTooLarge(w)
	case invalid != nil:
		Error(w, invalid)
	default:
		Error(w, domain.ErrInvalidInput)
	}
	return false
}
