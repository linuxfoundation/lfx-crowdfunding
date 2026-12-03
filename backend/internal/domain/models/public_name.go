// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package models

import (
	"regexp"
	"strings"
)

// AnonymousDonorName is shown for a donor who has no publishable name.
const AnonymousDonorName = "Anonymous"

// emailPattern matches an email address anywhere in a string, so a name like
// "Jane <jane@example.com>" is caught too.
var emailPattern = regexp.MustCompile(`[^\s@<>]+@[^\s@<>]+\.[^\s@<>]+`)

// LooksLikeEmail reports whether s contains an email address.
func LooksLikeEmail(s string) bool {
	return emailPattern.MatchString(s)
}

// PublicName returns the name that may be shown for this user on public pages
// (#513). Auth0 sets the name claim to the email address when an account has
// no name, so a name that looks like an email falls back to given name +
// family name. It returns "" when neither is publishable.
func (u User) PublicName() string {
	if name := strings.TrimSpace(u.Name); name != "" && !LooksLikeEmail(name) {
		return name
	}
	full := strings.TrimSpace(strings.TrimSpace(u.GivenName) + " " + strings.TrimSpace(u.FamilyName))
	if full != "" && !LooksLikeEmail(full) {
		return full
	}
	return ""
}

// PublicDisplayName returns name unless it looks like an email address, in
// which case it returns "". Use it for names that come without the user's
// given/family name, e.g. a cached sponsor name or a Ledger submitterName.
func PublicDisplayName(name string) string {
	if LooksLikeEmail(name) {
		return ""
	}
	return name
}
