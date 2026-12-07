// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"

	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain/models"
)

// ledgerSource is the interface the Syncer needs from the Ledger HTTP client.
// Defined at the point of consumption per constitution Principle III.
type ledgerSource interface {
	GetAllBalances(ctx context.Context) ([]models.LedgerRawBalance, error)
}

// orgLogoSource maps Ledger org keys to logos: domains to their b2b_org logo
// (#472), legacy CF org ids to the old org's logo (lfx-self-serve-ops#1647);
// domain.OrgLogoRepository.
type orgLogoSource interface {
	LogosByOrgKeys(ctx context.Context, keys []string) (map[string]string, error)
}

// syncResult carries the per-run counters logged on completion.
type syncResult struct {
	total    int // initiatives in CF DB eligible for sync
	matched  int // initiatives that had a Ledger entry
	upserted int // rows successfully written to initiative_ledger_stats
	skipped  int // initiatives with no matching Ledger entry
}

// Syncer orchestrates a single ledger-stats-sync run.
type Syncer struct {
	repo   domain.LedgerStatsRepository
	ledger ledgerSource
	// logos is optional: nil leaves org sponsors on generated avatars.
	logos  orgLogoSource
	logger *slog.Logger
}

// newSyncer returns a configured Syncer ready to call Run.
func newSyncer(repo domain.LedgerStatsRepository, ledger ledgerSource, logger *slog.Logger) *Syncer {
	return &Syncer{repo: repo, ledger: ledger, logger: logger}
}

// Run executes the full sync algorithm:
//  1. Load all non-archived/non-draft initiative IDs from CF DB.
//  2. Fetch the full bulk balance snapshot from the Ledger service.
//  3. Build an O(1) lookup index keyed by projectID.
//  4. Collect unique individual sponsor IDs for bulk enrichment.
//  5. Enrich individual sponsors with names and avatar URLs from CF DB.
//     Org sponsors carry their name from Ledger, and the logo of the
//     b2b_org their domain is matched to (#472).
//  6. Upsert matching rows into initiative_ledger_stats.
//  7. Return per-run counters for summary logging.
func (s *Syncer) Run(ctx context.Context) (syncResult, error) {
	// Step 1 — load initiative IDs
	initiativeIDs, err := s.repo.ListActiveSyncIDs(ctx)
	if err != nil {
		return syncResult{}, fmt.Errorf("list active initiative IDs: %w", err)
	}
	result := syncResult{total: len(initiativeIDs)}

	if len(initiativeIDs) == 0 {
		s.logger.InfoContext(ctx, "no active initiatives found — nothing to sync")
		return result, nil
	}

	// Step 2 — fetch all Ledger balances in one HTTP call
	rawBalances, err := s.ledger.GetAllBalances(ctx)
	if err != nil {
		return syncResult{}, fmt.Errorf("fetch ledger balances: %w", err)
	}

	// Step 3 — build O(1) lookup map
	balanceIndex := buildBalanceIndex(rawBalances)

	// Step 4 — collect unique user IDs across all balances for bulk DB lookup
	userIDs := collectSponsorUserIDs(rawBalances)

	// Step 5 — bulk lookup user details for sponsor enrichment
	userMap, err := s.repo.GetUsersByIDs(ctx, userIDs)
	if err != nil {
		return syncResult{}, fmt.Errorf("fetch user details for sponsors: %w", err)
	}

	// Step 5b — logos of the b2b_orgs matched to org sponsors' domains. A
	// failure only costs the logos: sponsors keep their generated avatars.
	orgLogos := s.orgSponsorLogos(ctx, rawBalances)

	// Step 6 — map and enrich each matching initiative
	toUpsert := make([]models.LedgerStats, 0, len(initiativeIDs))
	for _, id := range initiativeIDs {
		raw, ok := balanceIndex[id]
		if !ok {
			result.skipped++
			continue
		}
		toUpsert = append(toUpsert, mapBalance(raw, userMap, orgLogos))
		result.matched++
	}

	// Step 7 — bulk upsert
	if len(toUpsert) > 0 {
		n, err := s.repo.BulkUpsertLedgerStats(ctx, toUpsert)
		if err != nil {
			return syncResult{}, fmt.Errorf("bulk upsert initiative_ledger_stats: %w", err)
		}
		result.upserted = n
	}

	return result, nil
}

// buildBalanceIndex returns a map keyed by projectID for O(1) lookups.
// Entries with an empty projectID are silently dropped.
func buildBalanceIndex(balances []models.LedgerRawBalance) map[string]models.LedgerRawBalance {
	idx := make(map[string]models.LedgerRawBalance, len(balances))
	for _, b := range balances {
		if b.ProjectID == "" {
			continue
		}
		idx[b.ProjectID] = b
	}
	return idx
}

// collectSponsorUserIDs extracts unique, non-empty individual sponsor IDs from
// the sponsors field of every balance entry.  These are used for a single bulk
// SQL lookup to enrich the sponsors JSONB before writing.
func collectSponsorUserIDs(balances []models.LedgerRawBalance) (userIDs []string) {
	userSet := make(map[string]struct{})

	for i := range balances {
		for _, s := range balances[i].Sponsors.Individuals {
			if s.ID != "" {
				userSet[s.ID] = struct{}{}
			}
		}
	}

	userIDs = make([]string, 0, len(userSet))
	for id := range userSet {
		userIDs = append(userIDs, id)
	}
	return userIDs
}

// orgSponsorLogos returns the logo for each org sponsor key that has one. Ledger
// keys org buckets by domain, or by legacy CF org UUID for domainless rows.
func (s *Syncer) orgSponsorLogos(ctx context.Context, balances []models.LedgerRawBalance) map[string]string {
	if s.logos == nil {
		return nil
	}
	seen := map[string]struct{}{}
	keys := []string{}
	for i := range balances {
		for _, o := range balances[i].Sponsors.Orgs {
			if _, ok := seen[o.ID]; o.ID != "" && !ok {
				seen[o.ID] = struct{}{}
				keys = append(keys, o.ID)
			}
		}
	}
	logos, err := s.logos.LogosByOrgKeys(ctx, keys)
	if err != nil {
		s.logger.WarnContext(ctx, "org sponsor logo lookup failed, using generated avatars", "error", err)
		return nil
	}
	return logos
}

// mapBalance converts a LedgerRawBalance into a LedgerStats row ready for
// upsert, normalising Ledger fields and enriching sponsors.
//
// Normalisation rules:
//   - TotalDebit and FeeBalance are stored negative by Ledger; ABS both.
//   - TotalRaisedCents recovers gross donations even when Ledger records fund
//     disbursements as negative-amount "credit" transactions (txnType=credit,
//     amount<0), which corrupt raw.TotalCredit.  The correction is:
//     negSponsorAbs = Σ abs(sponsor.Total) for all sponsors with Total < 0
//     TotalRaisedCents = max(0, raw.TotalCredit + negSponsorAbs)
//     Derivation: raw.TotalCredit = grossPositive + negCreditSum, and
//     negSponsorAbs ≈ abs(negCreditSum), so their sum cancels the pollution
//     and yields grossPositive regardless of unattributed positive credits.
//   - negSponsorAbs is also added to TotalDebitedCents: negative-credit
//     transactions use a distinct txnType from proper debits, so there is
//     no overlap with raw.TotalDebit and no double-counting.
func mapBalance(
	raw models.LedgerRawBalance,
	userMap map[string]models.User,
	orgLogos map[string]string,
) models.LedgerStats {
	totalDebit := raw.TotalDebit
	if totalDebit < 0 {
		totalDebit = -totalDebit
	}
	feeBalance := raw.FeeBalance
	if feeBalance < 0 {
		feeBalance = -feeBalance
	}

	// Sum the absolute value of negative sponsor totals.
	// These represent disbursements that Ledger misrecords as negative-amount
	// credit transactions, corrupting raw.TotalCredit.
	var negSponsorAbs int64
	for _, o := range raw.Sponsors.Orgs {
		if o.Total < 0 {
			negSponsorAbs += -o.Total
		}
	}
	for _, u := range raw.Sponsors.Individuals {
		if u.Total < 0 {
			negSponsorAbs += -u.Total
		}
	}
	totalRaised := raw.TotalCredit + negSponsorAbs
	if totalRaised < 0 {
		totalRaised = 0
	}
	// Disbursements recorded as negative credits are real expenses not already
	// present in raw.TotalDebit (different txnType; no double-counting).
	totalDebit += negSponsorAbs

	// Enrich first so the supporter count is derived from the same data that
	// gets persisted to DB. enrichSponsors already drops entries with empty
	// IDs; the dedup set below guards against any upstream duplicates so the
	// count stays consistent with the sponsors JSONB column.
	// Only entries with a positive total are counted as supporters — negative
	// totals represent expense payouts to recipients, not donor contributions.
	enriched := enrichSponsors(raw.Sponsors, userMap, orgLogos)
	seen := make(map[string]struct{}, len(enriched.Orgs)+len(enriched.Individuals))
	for _, o := range enriched.Orgs {
		if o.Total > 0 {
			seen[o.ID] = struct{}{}
		}
	}
	for _, u := range enriched.Individuals {
		if u.Total > 0 {
			seen[u.ID] = struct{}{}
		}
	}

	return models.LedgerStats{
		InitiativeID:          raw.ProjectID,
		TotalRaisedCents:      totalRaised,
		TotalDebitedCents:     totalDebit,
		TotalBalanceCents:     raw.TotalBalance,
		AvailableBalanceCents: raw.AvailableBalance,
		FeeBalanceCents:       feeBalance,
		Supporters:            len(seen),
		Sponsors:              enriched,
	}
}

// enrichSponsors adds name + avatar data from CF DB to individual sponsors.
// Org sponsors carry the name Ledger returns and their b2b_org logo from
// orgLogos, keyed by sponsor ID, when there is one. Individuals whose IDs are
// not found in the DB are included with an empty Name so no sponsor data is
// silently dropped.
func enrichSponsors(
	raw models.LedgerRawSponsors,
	userMap map[string]models.User,
	orgLogos map[string]string,
) models.LedgerSponsorList {
	orgs := make([]models.LedgerSponsorOrg, 0, len(raw.Orgs))
	for _, s := range raw.Orgs {
		if s.ID == "" {
			continue
		}
		orgs = append(orgs, models.LedgerSponsorOrg{ID: s.ID, Name: s.Name, AvatarURL: orgLogos[s.ID], Total: s.Total})
	}

	individuals := make([]models.LedgerSponsorUser, 0, len(raw.Individuals))
	for _, s := range raw.Individuals {
		if s.ID == "" {
			continue
		}
		entry := models.LedgerSponsorUser{ID: s.ID, Total: s.Total}
		if user, ok := userMap[s.ID]; ok {
			// The cache is public: never store an email as the name (#513).
			entry.Name = cmp.Or(user.PublicName(), models.AnonymousDonorName)
			entry.AvatarURL = user.AvatarURL
		}
		individuals = append(individuals, entry)
	}

	return models.LedgerSponsorList{Orgs: orgs, Individuals: individuals}
}
