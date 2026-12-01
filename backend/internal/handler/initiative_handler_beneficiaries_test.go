// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain"
)

const beneficiariesTestID = "6f1c2c8e-4a0b-4b8e-9b7a-2d0f1e3c4b5a"

func getBeneficiaries(t *testing.T, repo *initiativeRepo, id string) *httptest.ResponseRecorder {
	t.Helper()
	h := newInitiativeHandler(repo, &initiativeUserRepo{})
	req := httptest.NewRequest(http.MethodGet, "/crowdfunding/initiatives/"+id+"/beneficiaries", nil)
	req = withURLParam(req, "id", id)
	w := httptest.NewRecorder()
	h.ListBeneficiaries(w, req)
	return w
}

func TestListBeneficiaries_ReturnsEmails(t *testing.T) {
	w := getBeneficiaries(t, &initiativeRepo{beneficiaryEmails: []string{"a@example.com", "b@example.com"}}, beneficiariesTestID)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Errorf("expected Cache-Control %q, got %q", "private, no-store", got)
	}
	if got := w.Header().Get("Vary"); got != "Authorization" {
		t.Errorf("expected Vary %q, got %q", "Authorization", got)
	}
	var body struct {
		Data []struct {
			Email string `json:"email"`
		} `json:"data"`
	}
	if err := json.NewDecoder(w.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Data) != 2 || body.Data[0].Email != "a@example.com" || body.Data[1].Email != "b@example.com" {
		t.Fatalf("unexpected data: %+v", body.Data)
	}
}

func TestListBeneficiaries_NoneReturnsEmptyArray(t *testing.T) {
	w := getBeneficiaries(t, &initiativeRepo{beneficiaryEmails: []string{}}, beneficiariesTestID)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if got := w.Body.String(); got != "{\"data\":[]}\n" && got != `{"data":[]}` {
		t.Errorf("expected an empty data array, got %s", got)
	}
}

func TestListBeneficiaries_Errors(t *testing.T) {
	tests := []struct {
		name string
		id   string
		err  error
		want int
	}{
		{name: "unknown initiative", id: beneficiariesTestID, err: domain.ErrInitiativeNotFound, want: http.StatusNotFound},
		{name: "non-uuid id", id: "my-slug", want: http.StatusNotFound},
		{name: "repo failure", id: beneficiariesTestID, err: errors.New("db timeout"), want: http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := getBeneficiaries(t, &initiativeRepo{beneficiaryErr: tt.err}, tt.id)
			if w.Code != tt.want {
				t.Fatalf("expected %d, got %d: %s", tt.want, w.Code, w.Body.String())
			}
			if got := w.Header().Get("Cache-Control"); got != "private, no-store" {
				t.Errorf("expected Cache-Control %q on an error, got %q", "private, no-store", got)
			}
			if got := w.Header().Get("Vary"); got != "Authorization" {
				t.Errorf("expected Vary %q on an error, got %q", "Authorization", got)
			}
		})
	}
}
