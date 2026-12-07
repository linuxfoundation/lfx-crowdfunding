// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain/models"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/infrastructure/clients"
)

// #513: Auth0 sets the name claim to the email address when an account has no
// name. No public donor-name path may return it.

// emailNameUsers returns, keyed by ID: a user whose name is an email but who
// has a given/family name, one with only the email, and a normal user.
func emailNameUsers() map[string]models.User {
	return map[string]models.User{
		"named":      {Name: "sam@example.com", GivenName: "Sam", FamilyName: "Lee"},
		"email-only": {Name: "kim@example.com"},
		"normal":     {Name: "Alice"},
	}
}

func assertNoEmail(t *testing.T, what, s string) {
	t.Helper()
	if strings.Contains(s, "@") || strings.Contains(s, "%40") {
		t.Errorf("%s leaks an email: %q", what, s)
	}
}

func TestFlattenSponsors_HidesEmailNamesFromOldCache(t *testing.T) {
	got := flattenSponsors(models.LedgerSponsorList{Individuals: []models.LedgerSponsorUser{
		{ID: "u1", Name: "kim@example.com", Total: 200},
		{ID: "u2", Name: "Alice", Total: 100},
	}}, nil)
	if got[0].Name != anonymousName || got[1].Name != "Alice" {
		t.Errorf("sponsors = %+v", got)
	}
	for _, s := range got {
		assertNoEmail(t, "sponsor avatar", s.AvatarURL)
	}
}

func TestGetPlatformDetails_HidesEmailNames(t *testing.T) {
	repo := &testStatisticsRepo{users: emailNameUsers()}
	ledger := &testLedgerClient{platformBalance: &clients.LedgerPlatformBalance{
		TopIndividuals: []clients.LedgerSponsorRaw{{ID: "named", Total: 300}, {ID: "email-only", Total: 200}, {ID: "normal", Total: 100}},
	}}
	svc := newStatsSvc(repo, ledger)
	svc.SetDonorPrivacyRepo(&fakeDonorPrivacy{anywhere: map[string]bool{}})

	details, err := svc.GetPlatformDetails(context.Background(), 10)
	if err != nil {
		t.Fatalf("GetPlatformDetails: %v", err)
	}
	want := []string{"Sam Lee", anonymousName, "Alice"}
	for i, w := range want {
		if details.TopIndividuals[i].Name != w {
			t.Errorf("top[%d] = %q, want %q", i, details.TopIndividuals[i].Name, w)
		}
	}
}

func TestGetRecentDonations_HidesEmailNames(t *testing.T) {
	repo := &testStatisticsRepo{users: emailNameUsers(), projectNames: map[string]string{"p1": "One"}}
	ledger := &testLedgerClient{recentDonations: []clients.LedgerRecentDonation{
		{TxnID: "named", ProjectID: "p1", UserID: "named", Amount: 100, SourceType: domain.LedgerSourceTypeStripe},
		{TxnID: "email-only", ProjectID: "p1", UserID: "email-only", Amount: 100, SourceType: domain.LedgerSourceTypeStripe},
		{TxnID: "no-user", ProjectID: "p1", UserID: "gone", SubmitterName: "pat@example.com", Amount: 100, SourceType: domain.LedgerSourceTypeStripe},
		{TxnID: "legacy-org", ProjectID: "p1", OrganizationID: "org-gone", SubmitterName: "pat@example.com", Amount: 100, SourceType: domain.LedgerSourceTypeStripe},
		{TxnID: "normal", ProjectID: "p1", UserID: "normal", Amount: 100, SourceType: domain.LedgerSourceTypeStripe},
	}}
	svc := newStatsSvc(repo, ledger)
	svc.SetDonorPrivacyRepo(&fakeDonorPrivacy{byInitiative: map[string]map[string]bool{}})

	resp, err := svc.GetRecentDonations(context.Background())
	if err != nil {
		t.Fatalf("GetRecentDonations: %v", err)
	}
	want := map[string]string{"named": "Sam Lee", "email-only": anonymousName, "no-user": anonymousName, "legacy-org": anonymousName, "normal": "Alice"}
	for _, d := range resp.Data {
		if d.DonorName != want[d.TxnID] {
			t.Errorf("%s = %q, want %q", d.TxnID, d.DonorName, want[d.TxnID])
		}
		assertNoEmail(t, d.TxnID+" avatar", d.DonorAvatarURL)
	}
}

func TestEnrichTransactionsFromDB_HidesEmailNamesOnPublicRows(t *testing.T) {
	repo := &mockRepoForEnrich{users: emailNameUsers()}
	txns := []models.Transaction{
		{ID: "named", LedgerUserID: "named", DonorName: "sam@example.com"},
		{ID: "email-only", LedgerUserID: "email-only", DonorName: "kim@example.com"},
		{ID: "no-user", LedgerUserID: "gone", DonorName: "pat@example.com"},
		{ID: "normal", LedgerUserID: "normal"},
		// Rows outside the user-ID path still carry the Ledger submitter name.
		{ID: "unnamed-org", LedgerUserID: "named", LedgerOrgID: "org-gone", DonorName: "pat@example.com"},
		{ID: "unnamed-org-named-submitter", LedgerOrgID: "org-gone", DonorName: "Pat Doe"},
		{ID: "no-ids", DonorName: "pat@example.com"},
	}
	enrichTransactionsFromDB(context.Background(), repo, nil, txns, true)

	want := map[string]string{
		"named": "Sam Lee", "email-only": anonymousName, "no-user": anonymousName, "normal": "Alice",
		"unnamed-org": anonymousName, "unnamed-org-named-submitter": "Pat Doe", "no-ids": anonymousName,
	}
	for _, tx := range txns {
		if tx.DonorName != want[tx.ID] {
			t.Errorf("%s = %q, want %q", tx.ID, tx.DonorName, want[tx.ID])
		}
		assertNoEmail(t, tx.ID+" avatar", tx.DonorLogoURL)
	}
}

func TestEnrichTransactionsFromDB_OwnRowsKeepStoredName(t *testing.T) {
	repo := &mockRepoForEnrich{users: emailNameUsers()}
	txns := []models.Transaction{
		{ID: "t1", LedgerUserID: "email-only"},
		{ID: "t2", LedgerOrgID: "org-gone", DonorName: "pat@example.com"},
	}
	enrichTransactionsFromDB(context.Background(), repo, nil, txns, false)
	if txns[0].DonorName != "kim@example.com" {
		t.Errorf("own row = %q, want the donor's stored name", txns[0].DonorName)
	}
	if txns[1].DonorName != "pat@example.com" {
		t.Errorf("own org row = %q, want the submitter name", txns[1].DonorName)
	}
}

func TestProjectDonationSummaries_HidesEmailNames(t *testing.T) {
	repo := &summaryInitiativeRepo{
		onGetUsersByIDs: func(context.Context, []string) (map[string]models.User, error) {
			return emailNameUsers(), nil
		},
	}
	got := projectDonationSummaries(context.Background(), repo, nil, []models.Donation{
		{ID: "named", UserID: "named"},
		{ID: "email-only", UserID: "email-only"},
		{ID: "normal", UserID: "normal"},
	})
	want := []string{"Sam Lee", anonymousName, "Alice"}
	for i, w := range want {
		if got[i].DonorName != w {
			t.Errorf("%s = %q, want %q", got[i].ID, got[i].DonorName, w)
		}
	}
}
