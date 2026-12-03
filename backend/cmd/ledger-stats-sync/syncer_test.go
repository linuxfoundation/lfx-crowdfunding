// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"testing"

	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain/models"
)

// ─── Mock implementations ────────────────────────────────────────────────────

type mockLedgerSource struct {
	balances []models.LedgerRawBalance
	err      error
}

func (m *mockLedgerSource) GetAllBalances(_ context.Context) ([]models.LedgerRawBalance, error) {
	return m.balances, m.err
}

type mockLedgerStatsRepo struct {
	initiativeIDs []string
	listErr       error
	userMap       map[string]models.User
	userErr       error
	upsertErr     error
	// captured for assertion
	capturedUpserts []models.LedgerStats
}

func (m *mockLedgerStatsRepo) ListActiveSyncIDs(_ context.Context) ([]string, error) {
	return m.initiativeIDs, m.listErr
}

func (m *mockLedgerStatsRepo) GetUsersByIDs(_ context.Context, _ []string) (map[string]models.User, error) {
	if m.userMap == nil {
		return map[string]models.User{}, m.userErr
	}
	return m.userMap, m.userErr
}

func (m *mockLedgerStatsRepo) BulkUpsertLedgerStats(_ context.Context, stats []models.LedgerStats) (int, error) {
	m.capturedUpserts = stats
	if m.upsertErr != nil {
		return 0, m.upsertErr
	}
	return len(stats), nil
}

// ─── buildBalanceIndex ───────────────────────────────────────────────────────

func TestBuildBalanceIndex(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    []models.LedgerRawBalance
		wantKeys []string
	}{
		{
			name:     "empty slice returns empty map",
			input:    nil,
			wantKeys: nil,
		},
		{
			name: "single entry indexed by projectID",
			input: []models.LedgerRawBalance{
				{ProjectID: "proj-1", TotalCredit: 100},
			},
			wantKeys: []string{"proj-1"},
		},
		{
			name: "empty projectID is dropped",
			input: []models.LedgerRawBalance{
				{ProjectID: "", TotalCredit: 999},
				{ProjectID: "proj-2", TotalCredit: 50},
			},
			wantKeys: []string{"proj-2"},
		},
		{
			name: "duplicate projectID — last writer wins",
			input: []models.LedgerRawBalance{
				{ProjectID: "proj-1", TotalCredit: 100},
				{ProjectID: "proj-1", TotalCredit: 200},
			},
			wantKeys: []string{"proj-1"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			idx := buildBalanceIndex(tc.input)

			if len(idx) != len(tc.wantKeys) {
				t.Fatalf("got %d keys, want %d", len(idx), len(tc.wantKeys))
			}
			for _, k := range tc.wantKeys {
				if _, ok := idx[k]; !ok {
					t.Errorf("expected key %q not found in index", k)
				}
			}
		})
	}
}

// ─── collectSponsorUserIDs ───────────────────────────────────────────────────────

func TestCollectSponsorUserIDs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		balances      []models.LedgerRawBalance
		wantUserCount int
	}{
		{
			name:          "empty balances returns an empty slice",
			balances:      nil,
			wantUserCount: 0,
		},
		{
			name: "single balance with sponsors",
			balances: []models.LedgerRawBalance{
				{Sponsors: models.LedgerRawSponsors{
					Orgs:        []models.LedgerRawSponsor{{ID: "org-1"}, {ID: "org-2"}},
					Individuals: []models.LedgerRawSponsor{{ID: "auth0|u1"}},
				}},
			},
			wantUserCount: 1,
		},
		{
			name: "empty strings are excluded",
			balances: []models.LedgerRawBalance{
				{Sponsors: models.LedgerRawSponsors{
					Orgs:        []models.LedgerRawSponsor{{ID: ""}, {ID: "org-1"}},
					Individuals: []models.LedgerRawSponsor{{ID: ""}},
				}},
			},
			wantUserCount: 0,
		},
		{
			name: "duplicates across balances are deduplicated",
			balances: []models.LedgerRawBalance{
				{Sponsors: models.LedgerRawSponsors{
					Orgs:        []models.LedgerRawSponsor{{ID: "org-1"}},
					Individuals: []models.LedgerRawSponsor{{ID: "auth0|u1"}},
				}},
				{Sponsors: models.LedgerRawSponsors{
					Orgs:        []models.LedgerRawSponsor{{ID: "org-1"}},
					Individuals: []models.LedgerRawSponsor{{ID: "auth0|u1"}},
				}},
			},
			wantUserCount: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			userIDs := collectSponsorUserIDs(tc.balances)

			if len(userIDs) != tc.wantUserCount {
				t.Errorf("user count: got %d, want %d", len(userIDs), tc.wantUserCount)
			}
		})
	}
}

// ─── mapBalance ──────────────────────────────────────────────────────────────

func TestMapBalance(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		raw              models.LedgerRawBalance
		wantTotalRaised  int64
		wantTotalDebited int64
		wantTotalBalance int64
		wantAvailable    int64
		wantFeeBalance   int64
		wantSupporters   int
	}{
		{
			name: "negative debit and fee are made positive",
			raw: models.LedgerRawBalance{
				ProjectID:        "p1",
				TotalCredit:      1000,
				TotalDebit:       -300,
				TotalBalance:     700,
				AvailableBalance: 650,
				FeeBalance:       -50,
				Sponsors: models.LedgerRawSponsors{
					Orgs:        []models.LedgerRawSponsor{{ID: "org-1", Total: 100}, {ID: "org-2", Total: 200}, {ID: "org-3", Total: 300}},
					Individuals: []models.LedgerRawSponsor{{ID: "auth0|u1", Total: 50}, {ID: "auth0|u2", Total: 75}},
				},
			},
			wantTotalRaised:  1000,
			wantTotalDebited: 300,
			wantTotalBalance: 700,
			wantAvailable:    650,
			wantFeeBalance:   50,
			wantSupporters:   5, // 3 orgs + 2 individuals (all positive totals)
		},
		{
			name: "org-only donors counted as supporters",
			raw: models.LedgerRawBalance{
				ProjectID:   "proj",
				TotalCredit: 72600000,
				Backers:     1, // Ledger backers field only counts individuals
				Sponsors: models.LedgerRawSponsors{
					Orgs:        []models.LedgerRawSponsor{{ID: "org-google", Total: 1000000}, {ID: "org-ms", Total: 500000}, {ID: "org-meta", Total: 250000}},
					Individuals: []models.LedgerRawSponsor{{ID: "auth0|u1", Total: 100}},
				},
			},
			wantTotalRaised: 72600000,
			wantSupporters:  4, // 3 orgs + 1 individual (not raw.Backers=1)
		},
		{
			name: "expense recipients with negative totals are not counted as supporters",
			raw: models.LedgerRawBalance{
				ProjectID: "sos",
				// TotalCredit = sum of all sponsor totals: 100000000 + (-50500) + (-100000) + 400 = 99849900
				TotalCredit: 99849900,
				Backers:     2,
				Sponsors: models.LedgerRawSponsors{
					// 1 donor org (positive) + 2 expense recipients (negative)
					Orgs: []models.LedgerRawSponsor{
						{ID: "org-google", Total: 100000000}, // donor ✓
						{ID: "org-illia", Total: -50500},     // expense recipient ✗
						{ID: "org-seth", Total: -100000},     // expense recipient ✗
					},
					// 1 donor individual (positive)
					Individuals: []models.LedgerRawSponsor{
						{ID: "auth0|michal", Total: 400}, // donor ✓
					},
				},
			},
			// sponsorPositiveSum = 100000000 + 400 = 100000400
			// totalRaised = max(99849900, 100000400) = 100000400
			// negCreditAbs = 100000400 - 99849900 = 150500 (= 50500 + 100000)
			wantTotalRaised:  100000400,
			wantTotalDebited: 150500, // disbursements from negative credits
			wantSupporters:   2,      // only positive-total entries: org-google + auth0|michal
		},
		{
			name: "empty IDs are excluded from supporter count",
			raw: models.LedgerRawBalance{
				// TotalCredit = sum of all sponsor totals including empty-ID entries
				TotalCredit: 400,
				Sponsors: models.LedgerRawSponsors{
					Orgs:        []models.LedgerRawSponsor{{ID: "", Total: 100}, {ID: "org-1", Total: 100}},
					Individuals: []models.LedgerRawSponsor{{ID: "", Total: 100}, {ID: "auth0|u1", Total: 100}},
				},
			},
			wantTotalRaised: 400,
			wantSupporters:  2, // empty IDs dropped; 1 org + 1 individual
		},
		{
			name: "duplicate IDs are counted once",
			raw: models.LedgerRawBalance{
				// TotalCredit = raw sum including duplicates as Ledger would compute it
				TotalCredit: 400,
				Sponsors: models.LedgerRawSponsors{
					Orgs:        []models.LedgerRawSponsor{{ID: "org-1", Total: 100}, {ID: "org-1", Total: 100}},
					Individuals: []models.LedgerRawSponsor{{ID: "auth0|u1", Total: 100}, {ID: "auth0|u1", Total: 100}},
				},
			},
			wantTotalRaised: 400,
			wantSupporters:  2, // deduped: 1 unique org + 1 unique individual
		},
		{
			name: "already positive debit and fee are unchanged",
			raw: models.LedgerRawBalance{
				TotalDebit: 100,
				FeeBalance: 20,
			},
			wantTotalDebited: 100,
			wantFeeBalance:   20,
		},
		{
			name: "zero fields remain zero",
			raw:  models.LedgerRawBalance{},
		},
		{
			// Edge case: negative totalCredit with no sponsors (e.g. no transactions
			// attributed to any org/user). negSponsorAbs=0, so nothing can be recovered.
			name: "negative totalCredit with no sponsors: zero raised, no disbursement data",
			raw: models.LedgerRawBalance{
				ProjectID:    "no-sponsors",
				TotalCredit:  -4609,
				TotalBalance: -4609,
			},
			wantTotalRaised:  0, // clamped: -4609 + 0 < 0
			wantTotalDebited: 0, // no attributed negative sponsors to derive disbursements from
			wantTotalBalance: -4609,
		},
		{
			// Real-world case: 2023 Ukraine KCD — Ledger records disbursements to
			// beneficiaries as negative-amount credit transactions, pulling
			// totalCredit below zero even though $8,125 was genuinely donated.
			name: "ukraine-kcd: negative credits are disbursements; real donations recovered from sponsors",
			raw: models.LedgerRawBalance{
				ProjectID:    "ukraine-kcd",
				TotalCredit:  -4609, // 812500 donations + (-817109) disbursements
				TotalBalance: -4609,
				Sponsors: models.LedgerRawSponsors{
					Orgs: []models.LedgerRawSponsor{
						{ID: "org-msft", Total: 350000},  // real donor ✓
						{ID: "org-lf-1", Total: -410859}, // disbursement recipient ✗
						{ID: "org-lf-2", Total: -406250}, // disbursement recipient ✗
					},
					Individuals: []models.LedgerRawSponsor{
						{ID: "auth0|donor1", Total: 462500}, // real donor ✓
					},
				},
			},
			// negSponsorAbs = 410859 + 406250 = 817109
			// totalRaised   = -4609 + 817109  = 812500  ($8,125.00)
			// totalDebit    = 0     + 817109  = 817109  ($8,171.09)
			wantTotalRaised:  812500,
			wantTotalDebited: 817109,
			wantTotalBalance: -4609,
			wantSupporters:   2, // org-msft + auth0|donor1
		},
		{
			// Reviewer edge case: unattributed positive credits exist so
			// raw.TotalCredit > sponsorPositiveSum.  The old sponsorPositiveSum
			// approach would have left negCreditAbs ≤ 0 and lost both the
			// gross-donations correction and the disbursement expense.
			// The negSponsorAbs formula handles this correctly.
			name: "unattributed positive credits plus negative-credit disbursement",
			raw: models.LedgerRawBalance{
				ProjectID: "mixed",
				// gross = 1_000_000 positive credits (800_000 attributed + 200_000 anon)
				// net   = 1_000_000 - 100_000 negative credit = 900_000
				TotalCredit: 900000,
				Sponsors: models.LedgerRawSponsors{
					Orgs: []models.LedgerRawSponsor{
						{ID: "org-a", Total: 800000},  // attributed donor ✓
						{ID: "org-b", Total: -100000}, // disbursement ✗
					},
					// 200_000 in anonymous/unattributed credits not in sponsors list
				},
			},
			// negSponsorAbs = 100_000
			// totalRaised   = 900_000 + 100_000 = 1_000_000 (gross; old formula gave 900_000)
			// totalDebit    = 0       + 100_000 = 100_000   (old formula gave 0)
			wantTotalRaised:  1000000,
			wantTotalDebited: 100000,
			wantSupporters:   1, // org-a only
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := mapBalance(tc.raw, nil, nil)

			if got.TotalRaisedCents != tc.wantTotalRaised {
				t.Errorf("TotalRaisedCents: got %d, want %d", got.TotalRaisedCents, tc.wantTotalRaised)
			}
			if got.TotalDebitedCents != tc.wantTotalDebited {
				t.Errorf("TotalDebitedCents: got %d, want %d", got.TotalDebitedCents, tc.wantTotalDebited)
			}
			if got.TotalBalanceCents != tc.wantTotalBalance {
				t.Errorf("TotalBalanceCents: got %d, want %d", got.TotalBalanceCents, tc.wantTotalBalance)
			}
			if got.AvailableBalanceCents != tc.wantAvailable {
				t.Errorf("AvailableBalanceCents: got %d, want %d", got.AvailableBalanceCents, tc.wantAvailable)
			}
			if got.FeeBalanceCents != tc.wantFeeBalance {
				t.Errorf("FeeBalanceCents: got %d, want %d", got.FeeBalanceCents, tc.wantFeeBalance)
			}
			if got.Supporters != tc.wantSupporters {
				t.Errorf("Supporters: got %d, want %d", got.Supporters, tc.wantSupporters)
			}
		})
	}
}

// ─── enrichSponsors ──────────────────────────────────────────────────────────

func TestEnrichSponsors(t *testing.T) {
	t.Parallel()

	userMap := map[string]models.User{
		"auth0|u1":         {ID: "auth0|u1", Name: "Jane Doe", AvatarURL: "http://avatar.io/jane.png"},
		"auth0|email":      {ID: "auth0|email", Name: "sam@example.com", GivenName: "Sam", FamilyName: "Lee"},
		"auth0|email-only": {ID: "auth0|email-only", Name: "kim@example.com"},
	}

	tests := []struct {
		name              string
		raw               models.LedgerRawSponsors
		wantOrgNames      []string
		wantOrgAvatarURLs []string
		wantUserNames     []string
	}{
		{
			name: "empty sponsors returns empty lists",
			raw:  models.LedgerRawSponsors{},
		},
		{
			name: "org keeps its Ledger name and known user is enriched",
			raw: models.LedgerRawSponsors{
				Orgs:        []models.LedgerRawSponsor{{ID: "lf.org", Name: "Linux Foundation", Total: 5000}},
				Individuals: []models.LedgerRawSponsor{{ID: "auth0|u1", Total: 200}},
			},
			wantOrgNames:      []string{"Linux Foundation"},
			wantOrgAvatarURLs: []string{""},
			wantUserNames:     []string{"Jane Doe"},
		},
		{
			name: "unknown IDs are included with empty name",
			raw: models.LedgerRawSponsors{
				Orgs:        []models.LedgerRawSponsor{{ID: "org-unknown"}},
				Individuals: []models.LedgerRawSponsor{{ID: "auth0|unknown"}},
			},
			wantOrgNames:  []string{""},
			wantUserNames: []string{""},
		},
		{
			name: "domain and legacy UUID buckets both keep the Ledger name and get no logo",
			raw: models.LedgerRawSponsors{
				Orgs: []models.LedgerRawSponsor{
					{ID: "acme.com", Name: "Acme Inc.", Total: 100},
					{ID: "org-1", Name: "LF as sent", Total: 100},
				},
			},
			wantOrgNames:      []string{"Acme Inc.", "LF as sent"},
			wantOrgAvatarURLs: []string{"", ""},
		},
		{
			// #513: Auth0 sets name to the email when an account has no name.
			name: "email names fall back to given + family name, else Anonymous",
			raw: models.LedgerRawSponsors{
				Individuals: []models.LedgerRawSponsor{{ID: "auth0|email", Total: 100}, {ID: "auth0|email-only", Total: 100}},
			},
			wantUserNames: []string{"Sam Lee", "Anonymous"},
		},
		{
			name: "empty ID strings are dropped",
			raw: models.LedgerRawSponsors{
				Orgs:        []models.LedgerRawSponsor{{ID: ""}, {ID: "org-1", Name: "Linux Foundation"}},
				Individuals: []models.LedgerRawSponsor{{ID: ""}},
			},
			wantOrgNames: []string{"Linux Foundation"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := enrichSponsors(tc.raw, userMap, nil)

			if len(got.Orgs) != len(tc.wantOrgNames) {
				t.Fatalf("orgs count: got %d, want %d", len(got.Orgs), len(tc.wantOrgNames))
			}
			for i, name := range tc.wantOrgNames {
				if got.Orgs[i].Name != name {
					t.Errorf("org[%d].Name: got %q, want %q", i, got.Orgs[i].Name, name)
				}
			}
			if len(tc.wantOrgAvatarURLs) > 0 {
				for i, url := range tc.wantOrgAvatarURLs {
					if got.Orgs[i].AvatarURL != url {
						t.Errorf("org[%d].AvatarURL: got %q, want %q", i, got.Orgs[i].AvatarURL, url)
					}
				}
			}
			if len(got.Individuals) != len(tc.wantUserNames) {
				t.Fatalf("individuals count: got %d, want %d", len(got.Individuals), len(tc.wantUserNames))
			}
			for i, name := range tc.wantUserNames {
				if got.Individuals[i].Name != name {
					t.Errorf("individual[%d].Name: got %q, want %q", i, got.Individuals[i].Name, name)
				}
			}
		})
	}
}

// ─── Syncer.Run ──────────────────────────────────────────────────────────────

func TestSyncer_Run_noActiveInitiatives(t *testing.T) {
	t.Parallel()

	repo := &mockLedgerStatsRepo{initiativeIDs: []string{}}
	ledger := &mockLedgerSource{}

	s := newSyncer(repo, ledger, discardLogger())
	result, err := s.Run(context.Background())

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.total != 0 || result.matched != 0 || result.upserted != 0 || result.skipped != 0 {
		t.Errorf("expected all-zero result, got %+v", result)
	}
	if len(repo.capturedUpserts) != 0 {
		t.Errorf("expected no upserts, got %d", len(repo.capturedUpserts))
	}
}

func TestSyncer_Run_skipsInitiativeWithNoLedgerEntry(t *testing.T) {
	t.Parallel()

	repo := &mockLedgerStatsRepo{
		initiativeIDs: []string{"init-1", "init-2"},
	}
	ledger := &mockLedgerSource{
		balances: []models.LedgerRawBalance{
			{ProjectID: "init-1", TotalCredit: 500},
			// init-2 is absent from Ledger
		},
	}

	s := newSyncer(repo, ledger, discardLogger())
	result, err := s.Run(context.Background())

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.total != 2 {
		t.Errorf("total: got %d, want 2", result.total)
	}
	if result.matched != 1 {
		t.Errorf("matched: got %d, want 1", result.matched)
	}
	if result.upserted != 1 {
		t.Errorf("upserted: got %d, want 1", result.upserted)
	}
	if result.skipped != 1 {
		t.Errorf("skipped: got %d, want 1", result.skipped)
	}
}

func TestSyncer_Run_upsertsWithEnrichedSponsors(t *testing.T) {
	t.Parallel()

	repo := &mockLedgerStatsRepo{
		initiativeIDs: []string{"init-1"},
		userMap: map[string]models.User{
			"auth0|user1": {ID: "auth0|user1", Name: "Alice", AvatarURL: "http://img.io/alice.png"},
		},
	}
	ledger := &mockLedgerSource{
		balances: []models.LedgerRawBalance{
			{
				ProjectID:        "init-1",
				TotalCredit:      1000,
				TotalDebit:       -200,
				TotalBalance:     800,
				AvailableBalance: 780,
				FeeBalance:       -20,
				Backers:          3,
				Sponsors: models.LedgerRawSponsors{
					Orgs:        []models.LedgerRawSponsor{{ID: "cncf.io", Name: "CNCF", Total: 700}},
					Individuals: []models.LedgerRawSponsor{{ID: "auth0|user1", Total: 100}},
				},
			},
		},
	}

	s := newSyncer(repo, ledger, discardLogger())
	result, err := s.Run(context.Background())

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.upserted != 1 {
		t.Fatalf("upserted: got %d, want 1", result.upserted)
	}

	got := repo.capturedUpserts[0]

	if got.InitiativeID != "init-1" {
		t.Errorf("InitiativeID: got %q, want init-1", got.InitiativeID)
	}
	if got.TotalRaisedCents != 1000 {
		t.Errorf("TotalRaisedCents: got %d, want 1000", got.TotalRaisedCents)
	}
	if got.TotalDebitedCents != 200 {
		t.Errorf("TotalDebitedCents: got %d, want 200 (ABS)", got.TotalDebitedCents)
	}
	if got.FeeBalanceCents != 20 {
		t.Errorf("FeeBalanceCents: got %d, want 20 (ABS)", got.FeeBalanceCents)
	}
	if got.Supporters != 2 { // 1 org + 1 individual
		t.Errorf("Supporters: got %d, want 2", got.Supporters)
	}

	if len(got.Sponsors.Orgs) != 1 {
		t.Fatalf("sponsors.orgs: got %d, want 1", len(got.Sponsors.Orgs))
	}
	if got.Sponsors.Orgs[0].Name != "CNCF" {
		t.Errorf("sponsors.orgs[0].Name: got %q, want CNCF", got.Sponsors.Orgs[0].Name)
	}
	if got.Sponsors.Orgs[0].AvatarURL != "" {
		t.Errorf("sponsors.orgs[0].AvatarURL: got %q, want empty", got.Sponsors.Orgs[0].AvatarURL)
	}

	if len(got.Sponsors.Individuals) != 1 {
		t.Fatalf("sponsors.individuals: got %d, want 1", len(got.Sponsors.Individuals))
	}
	if got.Sponsors.Individuals[0].Name != "Alice" {
		t.Errorf("sponsors.individuals[0].Name: got %q, want Alice", got.Sponsors.Individuals[0].Name)
	}
}

func TestSyncer_Run_propagatesLedgerError(t *testing.T) {
	t.Parallel()

	repo := &mockLedgerStatsRepo{
		initiativeIDs: []string{"init-1"},
	}
	ledger := &mockLedgerSource{err: fmt.Errorf("ledger service unavailable")}

	s := newSyncer(repo, ledger, discardLogger())
	_, err := s.Run(context.Background())

	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestSyncer_Run_propagatesListError(t *testing.T) {
	t.Parallel()

	repo := &mockLedgerStatsRepo{listErr: errors.New("db connection lost")}
	ledger := &mockLedgerSource{}

	s := newSyncer(repo, ledger, discardLogger())
	_, err := s.Run(context.Background())

	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestSyncer_Run_propagatesUpsertError(t *testing.T) {
	t.Parallel()

	repo := &mockLedgerStatsRepo{
		initiativeIDs: []string{"init-1"},
		upsertErr:     errors.New("constraint violation"),
	}
	ledger := &mockLedgerSource{
		balances: []models.LedgerRawBalance{{ProjectID: "init-1"}},
	}

	s := newSyncer(repo, ledger, discardLogger())
	_, err := s.Run(context.Background())

	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

// TestSyncer_Run_multipleInitiativesAllMatched verifies all three counters
// (total, matched, upserted) when every initiative has a Ledger entry.
func TestSyncer_Run_multipleInitiativesAllMatched(t *testing.T) {
	t.Parallel()

	ids := []string{"a", "b", "c"}
	balances := make([]models.LedgerRawBalance, len(ids))
	for i, id := range ids {
		balances[i] = models.LedgerRawBalance{ProjectID: id, TotalCredit: int64(i+1) * 100}
	}

	repo := &mockLedgerStatsRepo{initiativeIDs: ids}
	ledger := &mockLedgerSource{balances: balances}

	s := newSyncer(repo, ledger, discardLogger())
	result, err := s.Run(context.Background())

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.total != 3 {
		t.Errorf("total: got %d, want 3", result.total)
	}
	if result.matched != 3 {
		t.Errorf("matched: got %d, want 3", result.matched)
	}
	if result.upserted != 3 {
		t.Errorf("upserted: got %d, want 3", result.upserted)
	}
	if result.skipped != 0 {
		t.Errorf("skipped: got %d, want 0", result.skipped)
	}

	// Verify mapped TotalRaisedCents for each captured upsert.
	captured := make(map[string]int64, len(repo.capturedUpserts))
	for _, u := range repo.capturedUpserts {
		captured[u.InitiativeID] = u.TotalRaisedCents
	}
	for i, id := range ids {
		want := int64(i+1) * 100
		if captured[id] != want {
			t.Errorf("initiative %q TotalRaisedCents: got %d, want %d", id, captured[id], want)
		}
	}
}

// TestSyncer_Run_sponsorUserIDsCollectedForBulkLookup verifies that all unique
// sponsor IDs across multiple balances are passed to the repo lookups.
func TestSyncer_Run_sponsorUserIDsCollectedForBulkLookup(t *testing.T) {
	t.Parallel()

	// Track which user IDs were requested; org sponsors are not looked up.
	var gotUserIDs []string

	repo := &mockCapturingRepo{
		base: &mockLedgerStatsRepo{
			initiativeIDs: []string{"i1", "i2"},
		},
		captureUserIDs: &gotUserIDs,
	}
	ledger := &mockLedgerSource{
		balances: []models.LedgerRawBalance{
			{ProjectID: "i1", Sponsors: models.LedgerRawSponsors{
				Orgs: []models.LedgerRawSponsor{{ID: "org-a"}}, Individuals: []models.LedgerRawSponsor{{ID: "u1"}},
			}},
			{ProjectID: "i2", Sponsors: models.LedgerRawSponsors{
				Orgs: []models.LedgerRawSponsor{{ID: "org-b"}, {ID: "org-a"}}, Individuals: []models.LedgerRawSponsor{{ID: "u2"}, {ID: "u1"}},
			}},
		},
	}

	s := newSyncer(repo, ledger, discardLogger())
	if _, err := s.Run(context.Background()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	sort.Strings(gotUserIDs)

	wantUsers := []string{"u1", "u2"}

	if fmt.Sprint(gotUserIDs) != fmt.Sprint(wantUsers) {
		t.Errorf("user IDs: got %v, want %v", gotUserIDs, wantUsers)
	}
}

// mockCapturingRepo wraps mockLedgerStatsRepo and captures the IDs passed to
// the user lookup calls for assertion in tests.
type mockCapturingRepo struct {
	base           *mockLedgerStatsRepo
	captureUserIDs *[]string
}

func (r *mockCapturingRepo) ListActiveSyncIDs(ctx context.Context) ([]string, error) {
	return r.base.ListActiveSyncIDs(ctx)
}

func (r *mockCapturingRepo) GetOwnerInfoBySlug(_ context.Context, _ string) (models.OwnerInfo, error) {
	return models.OwnerInfo{}, nil
}
func (r *mockCapturingRepo) ListBeneficiaryEmails(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}
func (r *mockCapturingRepo) ListPublished(_ context.Context) ([]models.InitiativeSummary, error) {
	return nil, nil
}

func (r *mockCapturingRepo) GetUsersByIDs(ctx context.Context, userIDs []string) (map[string]models.User, error) {
	*r.captureUserIDs = append(*r.captureUserIDs, userIDs...)
	sort.Strings(*r.captureUserIDs)
	// deduplicate
	deduped := make([]string, 0, len(*r.captureUserIDs))
	seen := map[string]struct{}{}
	for _, id := range *r.captureUserIDs {
		if _, ok := seen[id]; !ok {
			deduped = append(deduped, id)
			seen[id] = struct{}{}
		}
	}
	*r.captureUserIDs = deduped
	return r.base.GetUsersByIDs(ctx, userIDs)
}

func (r *mockCapturingRepo) BulkUpsertLedgerStats(ctx context.Context, stats []models.LedgerStats) (int, error) {
	return r.base.BulkUpsertLedgerStats(ctx, stats)
}

// ─── helpers ─────────────────────────────────────────────────────────────────

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(nopWriter{}, nil))
}

type nopWriter struct{}

func (nopWriter) Write(p []byte) (int, error) { return len(p), nil }

type fakeOrgLogos struct {
	logos map[string]string
	err   error
	asked []string
}

func (f *fakeOrgLogos) LogosByOrgKeys(_ context.Context, keys []string) (map[string]string, error) {
	f.asked = append(f.asked, keys...)
	return f.logos, f.err
}

const legacyOrgID = "5213987d-0000-4000-8000-000000000000"

func orgLogoBalances() []models.LedgerRawBalance {
	return []models.LedgerRawBalance{
		{ProjectID: "init-1", TotalCredit: 300, Sponsors: models.LedgerRawSponsors{
			Orgs: []models.LedgerRawSponsor{{ID: "cncf.io", Name: "CNCF", Total: 200}, {ID: "nologo.org", Name: "No Logo", Total: 100}},
		}},
		// A legacy CF org with no domain: Ledger keys it by the old org UUID.
		{ProjectID: "init-2", TotalCredit: 130, Sponsors: models.LedgerRawSponsors{
			Orgs: []models.LedgerRawSponsor{{ID: "cncf.io", Name: "CNCF", Total: 50}, {ID: legacyOrgID, Name: "Legacy Org", Total: 80}},
		}},
	}
}

func TestSyncer_Run_orgSponsorLogos(t *testing.T) {
	t.Parallel()

	repo := &mockLedgerStatsRepo{initiativeIDs: []string{"init-1", "init-2"}}
	logos := &fakeOrgLogos{logos: map[string]string{
		"cncf.io":   "https://cdn.example/cncf.png",
		legacyOrgID: "https://uploads.example/legacy.png",
	}}
	s := newSyncer(repo, &mockLedgerSource{balances: orgLogoBalances()}, discardLogger())
	s.logos = logos

	if _, err := s.Run(context.Background()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Each org key is looked up once across all initiatives.
	if len(logos.asked) != 3 {
		t.Errorf("asked = %v, want cncf.io, nologo.org and the legacy id once each", logos.asked)
	}
	got := map[string]string{}
	for _, st := range repo.capturedUpserts {
		for _, o := range st.Sponsors.Orgs {
			got[st.InitiativeID+"/"+o.ID] = o.AvatarURL
		}
	}
	want := map[string]string{
		"init-1/cncf.io":        "https://cdn.example/cncf.png",
		"init-1/nologo.org":     "",
		"init-2/cncf.io":        "https://cdn.example/cncf.png",
		"init-2/" + legacyOrgID: "https://uploads.example/legacy.png",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("org avatars = %v, want %v", got, want)
	}
}

func TestSyncer_Run_orgSponsorLogoFailureKeepsSyncing(t *testing.T) {
	t.Parallel()

	repo := &mockLedgerStatsRepo{initiativeIDs: []string{"init-1", "init-2"}}
	s := newSyncer(repo, &mockLedgerSource{balances: orgLogoBalances()}, discardLogger())
	s.logos = &fakeOrgLogos{err: errors.New("db down")}

	result, err := s.Run(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.upserted != 2 {
		t.Errorf("upserted = %d, want 2", result.upserted)
	}
	for _, st := range repo.capturedUpserts {
		for _, o := range st.Sponsors.Orgs {
			if o.AvatarURL != "" {
				t.Errorf("%s/%s avatar = %q, want none", st.InitiativeID, o.ID, o.AvatarURL)
			}
		}
	}
}
