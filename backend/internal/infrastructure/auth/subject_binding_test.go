// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package auth

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain/models"
)

func TestRequireSubjectBinding(t *testing.T) {
	// A migrated row whose username is a hashed subject, not an LF username.
	hashed := subjectForUsername("john doe")[len("auth0|"):]
	heimdall := func(username string) *models.Principal {
		return &models.Principal{Username: username, UserID: username, IsHeimdallIssued: true}
	}
	row := func(username, legacyUserID string) *models.User {
		return &models.User{ID: "u1", Username: username, LegacyUserID: legacyUserID}
	}
	tests := []struct {
		name string
		p    *models.Principal
		row  *models.User
		err  error
		want int
	}{
		{"username equal to a migrated github row", heimdall("456789"), row("456789", "github|456789"), nil, http.StatusForbidden},
		{"row bound to another subject", heimdall("bob"), row("bob", "auth0|alice"), nil, http.StatusForbidden},
		{"row bound to a non-subject marker", heimdall("gdpr_delete_1"), row("gdpr_delete_1", "gdpr_delete_1"), nil, http.StatusForbidden},
		{"migrated row keyed by a hashed subject", heimdall(hashed), row(hashed, "auth0|"+hashed), nil, http.StatusForbidden},
		{"migrated row keyed by a hex id", heimdall("abcdef0123456789abcdef01"), row("abcdef0123456789abcdef01", "auth0|abcdef0123456789abcdef01"), nil, http.StatusForbidden},
		{"hex username bound to its mapped subject", heimdall("abcdef0123456789abcdef01"), row("abcdef0123456789abcdef01", subjectForUsername("abcdef0123456789abcdef01")), nil, http.StatusOK},
		{"row bound to the username's subject", heimdall("jdoe"), row("jdoe", "auth0|jdoe"), nil, http.StatusOK},
		{"hashed username bound to its mapped subject", heimdall("john doe"), row("john doe", subjectForUsername("john doe")), nil, http.StatusOK},
		{"migrated row for a username the mapping hashes", heimdall("o'brien"), row("o'brien", "auth0|o'brien"), nil, http.StatusOK},
		{"row without legacy id", heimdall("bob"), &models.User{Username: "bob"}, nil, http.StatusOK},
		{"first login, no row", heimdall("new"), nil, domain.ErrUserNotFound, http.StatusOK},
		{"mock bypass exempt", &models.Principal{Username: "dev-user-001", UserID: "dev-user-001", IsMockBypass: true}, row("dev-user-001", "github|1"), nil, http.StatusOK},
		{"lookup outage is 503, not a pass", heimdall("bob"), nil, errors.New("db down"), http.StatusServiceUnavailable},
		{"no principal", nil, nil, nil, http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lookup := func(context.Context, string) (*models.User, error) { return tt.row, tt.err }
			h := RequireSubjectBinding(lookup, slog.Default())(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			r := httptest.NewRequest(http.MethodGet, "/crowdfunding/me/initiatives", nil)
			if tt.p != nil {
				r = r.WithContext(ContextWithPrincipal(r.Context(), tt.p))
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tt.want {
				t.Errorf("got %d, want %d", w.Code, tt.want)
			}
		})
	}
}

// Expected values come from auth-service's mapUsernameToSub and the
// akamensky/base58 version it pins, so a drift from either fails here.
func TestSubjectForUsername(t *testing.T) {
	for username, want := range map[string]string{
		"jdoe":                     "auth0|jdoe",
		"456789":                   "auth0|456789",
		"j":                        "auth0|64Cfpe55N67braL7kgBvJvcijnLAreyYuR6KLeg58PRRGE1vqUzHpYBH2wqqNWhtMid3nCVwz9qfCW79LsJvxX2Q",
		"john doe":                 "auth0|4SGwxQjP56dXYhTs8ciTaB6eXntjuc6WT3zfUt2sLsLpibx4BoWZ5P4RT5Fx1rYojfhW6N3p14TmxmuuqCcs2QRf",
		"o'brien":                  "auth0|5MNeLYgXBTk3EkfcieVLqg5TrVnof6KFmLXJoTXUKKAbssefncceNAcfEfDz4yFSorhneUjDKVWVY2cSJUzmEAte",
		"0123456789abcdef01234567": "auth0|3TjHYyavZDgNgHjy8pnsNZAD7Ek7bVyv9NRnF5384aAmUdvqh2NADaPWr1k1QyX2sbs8Yoh2m5wV7BdMwmpkstf2",
	} {
		if got := subjectForUsername(username); got != want {
			t.Errorf("subjectForUsername(%q) = %q, want %q", username, got, want)
		}
	}
}

func TestBase58Encode(t *testing.T) {
	for _, tt := range []struct {
		in   []byte
		want string
	}{
		{nil, ""},
		{[]byte{0x00}, "1"},
		{[]byte{0x00, 0x00, 0xff}, "115Q"},
		{[]byte{0x00, 0x01, 0x02, 0x03}, "1Ldp"},
		{[]byte{0xff}, "5Q"},
		{[]byte{0x61}, "2g"},
	} {
		if got := base58Encode(tt.in); got != tt.want {
			t.Errorf("base58Encode(%x) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
