// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package models

import "testing"

func TestLooksLikeEmail(t *testing.T) {
	tests := map[string]bool{
		"jane@example.com":         true,
		"Jane <jane@example.com>":  true,
		"jane.doe+cf@mail.co.uk":   true,
		"Jane Doe":                 false,
		"@jane":                    false,
		"Jane @ Acme":              false,
		"":                         false,
		"jane@localhost":           false,
		"Ünïcödé Nämé":             false,
		"first.last@sub.domain.io": true,
	}
	for in, want := range tests {
		if got := LooksLikeEmail(in); got != want {
			t.Errorf("LooksLikeEmail(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestUserPublicName(t *testing.T) {
	tests := []struct {
		name string
		user User
		want string
	}{
		{"real name", User{Name: "Jane Doe", GivenName: "J", FamilyName: "D"}, "Jane Doe"},
		{"email name falls back to given + family", User{Name: "jane@example.com", GivenName: "Jane", FamilyName: "Doe"}, "Jane Doe"},
		{"email name, given name only", User{Name: "jane@example.com", GivenName: "Jane"}, "Jane"},
		{"email name, no other name", User{Name: "jane@example.com"}, ""},
		{"email name, given name is an email too", User{Name: "jane@example.com", GivenName: "jane@example.com"}, ""},
		{"empty name falls back to given + family", User{GivenName: " Jane ", FamilyName: "Doe"}, "Jane Doe"},
		{"nothing", User{}, ""},
	}
	for _, tc := range tests {
		if got := tc.user.PublicName(); got != tc.want {
			t.Errorf("%s: PublicName() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestPublicDisplayName(t *testing.T) {
	if got := PublicDisplayName("jane@example.com"); got != "" {
		t.Errorf("email = %q, want empty", got)
	}
	if got := PublicDisplayName("Jane Doe"); got != "Jane Doe" {
		t.Errorf("name = %q", got)
	}
}
