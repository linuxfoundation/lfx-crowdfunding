// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package handler

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain"
)

func TestLimitRequestBody(t *testing.T) {
	const limit = 64
	fits := `{"name":"` + strings.Repeat("a", limit-len(`{"name":""}`)) + `"}`
	over := `{"name":"` + strings.Repeat("a", limit) + `"}`

	tests := []struct {
		name       string
		body       string
		chunked    bool // no declared Content-Length
		invalid    error
		wantStatus int
		wantBody   string
		wantCalled bool
	}{
		{name: "body at the limit", body: fits, wantStatus: http.StatusOK, wantCalled: true},
		{name: "declared length over the limit", body: over, wantStatus: http.StatusRequestEntityTooLarge, wantBody: "request body too large"},
		{name: "undeclared length at the limit", body: fits, chunked: true, wantStatus: http.StatusOK, wantCalled: true},
		{name: "undeclared length over the limit", body: over, chunked: true, wantStatus: http.StatusRequestEntityTooLarge, wantBody: "request body too large", wantCalled: true},
		{name: "malformed body", body: `{not json`, wantStatus: http.StatusBadRequest, wantBody: "invalid input", wantCalled: true},
		{name: "malformed body, handler's own message", body: `{not json`, invalid: fmt.Errorf("%w: anonymous (boolean) is required", domain.ErrInvalidInput), wantStatus: http.StatusBadRequest, wantBody: "anonymous (boolean) is required", wantCalled: true},
		{name: "no body", body: "", wantStatus: http.StatusBadRequest, wantBody: "invalid input", wantCalled: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			called := false
			h := LimitRequestBody(limit)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				var input struct {
					Name string `json:"name"`
				}
				if !decodeJSON(w, r, &input, tt.invalid) {
					return
				}
				w.WriteHeader(http.StatusOK)
			}))

			var body io.Reader = strings.NewReader(tt.body)
			if tt.chunked {
				body = io.NopCloser(body) // hides the length, as a chunked upload does
			}
			r := httptest.NewRequest(http.MethodPost, "/crowdfunding/me/initiatives", body)
			if tt.chunked && r.ContentLength != -1 {
				t.Fatalf("test setup: ContentLength = %d, want -1", r.ContentLength)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)

			if w.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d (body %q)", w.Code, tt.wantStatus, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), tt.wantBody) {
				t.Errorf("body = %q, want it to contain %q", w.Body.String(), tt.wantBody)
			}
			if called != tt.wantCalled {
				t.Errorf("handler called = %v, want %v", called, tt.wantCalled)
			}
		})
	}
}

// The cap stops the read: a handler never sees more than the limit.
func TestLimitRequestBody_StopsReading(t *testing.T) {
	const limit = 64
	var read int
	h := LimitRequestBody(limit)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		read = len(b)
	}))
	r := httptest.NewRequest(http.MethodPost, "/", io.NopCloser(strings.NewReader(strings.Repeat("a", 10*limit))))
	h.ServeHTTP(httptest.NewRecorder(), r)
	if read != limit {
		t.Errorf("handler read %d bytes, want %d", read, limit)
	}
}
