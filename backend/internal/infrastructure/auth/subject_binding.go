// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package auth

import (
	"context"
	"crypto/sha512"
	"errors"
	"log/slog"
	"math/big"
	"net/http"
	"slices"

	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain/models"
)

// UserLookup resolves a users row by LF SSO username (UserRepository.GetByUsername).
type UserLookup func(ctx context.Context, username string) (*models.User, error)

// maxUsernameLen is the longest LF SSO username (the signup rule and safeUsernameRE agree).
const maxUsernameLen = 60

// subjectForUsername mirrors auth-service's username_to_sub
// (lfx-v2-auth-service internal/service/username_mapping.go): a safe username
// maps to auth0|<username>, any other to auth0|base58(sha512(username)).
func subjectForUsername(username string) string {
	if safeUsernameRE.MatchString(username) && !hexUsernameRE.MatchString(username) {
		return "auth0|" + username
	}
	sum := sha512.Sum512([]byte(username))
	return "auth0|" + base58Encode(sum[:])
}

// base58Encode matches github.com/akamensky/base58 Encode, which auth-service uses.
// ponytail: 15 lines of stdlib instead of a dependency; the tests pin it to that library's output.
func base58Encode(b []byte) string {
	const alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
	x, radix, mod := new(big.Int).SetBytes(b), big.NewInt(58), new(big.Int)
	var out []byte
	for x.Sign() > 0 {
		x.DivMod(x, radix, mod)
		out = append(out, alphabet[mod.Int64()])
	}
	for _, c := range b {
		if c != 0 {
			break
		}
		out = append(out, alphabet[0])
	}
	slices.Reverse(out)
	return string(out)
}

// boundToUsername reports whether legacyUserID is a subject this username
// stands for: the one auth-service maps it to, or auth0|<username> itself, which
// is what a migrated row holds for a username the mapping would hash. Two
// shapes never take that second form, because there the row's username is an
// Auth0 id rather than an LF username: a hex id, and anything past the length
// cap (a hashed subject).
func boundToUsername(legacyUserID, username string) bool {
	if legacyUserID == subjectForUsername(username) {
		return true
	}
	if hexUsernameRE.MatchString(username) || len(username) > maxUsernameLen {
		return false
	}
	return legacyUserID == "auth0|"+username
}

// RequireSubjectBinding rejects a caller whose username resolves to a users row
// bound (legacy_user_id) to a subject that username does not stand for, such as
// a migrated row whose username is another provider's bare id. Must run after
// Middleware.
//
// Tokens carry the username but no Auth0 sub, so the subject is derived from
// the username the way auth-service does. The local mock-bypass principal is
// exempt. Rows without a legacy_user_id (and callers with no row yet) pass
// through.
func RequireSubjectBinding(lookup UserLookup, logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p := PrincipalFromContext(r.Context())
			if p == nil {
				jsonError(w, http.StatusUnauthorized, "authentication required")
				return
			}
			if p.IsMockBypass {
				next.ServeHTTP(w, r)
				return
			}
			u, err := lookup(r.Context(), p.Username)
			switch {
			case errors.Is(err, domain.ErrUserNotFound):
				// First login: no row yet. SyncProfile creates it.
			case err != nil:
				logger.ErrorContext(r.Context(), "auth: subject binding lookup failed", "error", err)
				jsonError(w, http.StatusServiceUnavailable, "upstream unavailable")
				return
			case u.LegacyUserID != "" && !boundToUsername(u.LegacyUserID, p.Username):
				logger.WarnContext(r.Context(), "auth: the legacy_user_id bound to this username belongs to another subject",
					"path", r.URL.Path)
				jsonError(w, http.StatusForbidden, "identity mismatch")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
