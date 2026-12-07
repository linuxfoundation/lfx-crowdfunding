// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package service contains the orchestration layer for the initiatives domain.
package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/config"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain/models"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/infrastructure/clients"
	"go.opentelemetry.io/otel"
)

var statisticsSvcTracer = otel.Tracer("statistics-service")

const (
	donorTypeOrganization = "organization"
	donorTypeIndividual   = "individual"
	unknownOrgName        = "Unknown Organization"
	anonymousName         = models.AnonymousDonorName
)

// StatisticsService provides platform-wide aggregate data.
type StatisticsService struct {
	repo         domain.StatisticsRepository
	ledgerClient clients.LedgerClient
	privacy      domain.DonorPrivacyRepository // nil in tests; nil hides no donor
	orgLogos     domain.OrgLogoRepository      // nil in tests; nil shows generated org avatars
}

// SetOrgLogoRepo wires the b2b_org logos shown for org donors (#472).
func (s *StatisticsService) SetOrgLogoRepo(r domain.OrgLogoRepository) {
	s.orgLogos = r
}

// NewStatisticsService returns a StatisticsService.
func NewStatisticsService(repo domain.StatisticsRepository, ledgerClient clients.LedgerClient) *StatisticsService {
	return &StatisticsService{repo: repo, ledgerClient: ledgerClient}
}

// SetDonorPrivacyRepo wires the anonymous-donor lookups used to hide donors on
// platform-wide donor lists (#466).
func (s *StatisticsService) SetDonorPrivacyRepo(r domain.DonorPrivacyRepository) {
	s.privacy = r
}

// anonymousLedgerUsers returns a check for "has this ledger user hidden their
// name anywhere". A nil repo hides nobody; a failed lookup hides everyone.
func (s *StatisticsService) anonymousLedgerUsers(ctx context.Context, ledgerUserIDs []string) func(string) bool {
	if s.privacy == nil || len(ledgerUserIDs) == 0 {
		return func(string) bool { return false }
	}
	hidden, err := s.privacy.AnonymousLedgerUsers(ctx, ledgerUserIDs)
	if err != nil {
		slog.WarnContext(ctx, "anonymous donor lookup failed; hiding every individual donor", "error", err)
		return func(string) bool { return true }
	}
	return func(id string) bool { return hidden[id] }
}

// GetPlatformStatistics returns platform-wide aggregates for the landing page.
func (s *StatisticsService) GetPlatformStatistics(ctx context.Context) (*models.PlatformStatistics, error) {
	ctx, span := statisticsSvcTracer.Start(ctx, "StatisticsService.GetPlatformStatistics")
	defer span.End()

	stats, err := s.repo.GetPlatformStatistics(ctx)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("get platform statistics: %w", err)
	}
	return stats, nil
}

// GetPlatformDetails returns category totals, donor split, and top sponsors
// by fetching from the Ledger service and enriching individual sponsors from CF DB.
func (s *StatisticsService) GetPlatformDetails(ctx context.Context, topLimit int) (*models.PlatformDetails, error) {
	ctx, span := statisticsSvcTracer.Start(ctx, "StatisticsService.GetPlatformDetails")
	defer span.End()

	raw, err := s.ledgerClient.GetPlatformBalance(ctx, topLimit)
	if err != nil {
		span.RecordError(err)
		if errors.Is(err, domain.ErrUpstreamUnavailable) {
			return &models.PlatformDetails{
				Categories:       []models.CategoryTotal{},
				TopOrganizations: []models.SponsorEntry{},
				TopIndividuals:   []models.SponsorEntry{},
			}, nil
		}
		return nil, fmt.Errorf("get platform balance: %w", err)
	}

	// Collect IDs for enrichment. Individual IDs from Ledger are Auth0 subjects
	// (legacy_user_id), not internal UUIDs. Orgs carry their name from Ledger.
	userIDs := make([]string, 0, len(raw.TopIndividuals))
	for _, u := range raw.TopIndividuals {
		if u.ID != "" {
			userIDs = append(userIDs, u.ID)
		}
	}

	users, err := s.repo.GetUsersByLegacyIDs(ctx, userIDs)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("enrich sponsor users: %w", err)
	}

	out := &models.PlatformDetails{
		TotalRaisedCents:   raw.OrganizationsCents + raw.IndividualsCents,
		TotalSupporters:    raw.TotalSupporters,
		OrganizationsCents: raw.OrganizationsCents,
		IndividualsCents:   raw.IndividualsCents,
		Categories:         []models.CategoryTotal{},
		TopOrganizations:   []models.SponsorEntry{},
		TopIndividuals:     []models.SponsorEntry{},
	}
	for _, c := range raw.Categories {
		out.Categories = append(out.Categories, models.CategoryTotal{
			Name:       c.Name,
			TotalCents: c.TotalCents,
			Count:      c.Count,
		})
	}
	// Ledger keys org buckets by domain, else legacy CF org id, so the IDs map
	// straight to logos (#472, lfx-self-serve-ops#1647).
	orgKeys := make([]string, 0, len(raw.TopOrganizations))
	for _, o := range raw.TopOrganizations {
		orgKeys = append(orgKeys, o.ID)
	}
	logos := orgLogos(ctx, s.orgLogos, orgKeys)
	for _, o := range raw.TopOrganizations {
		entry := models.SponsorEntry{ID: o.ID, Name: cmp.Or(o.Name, unknownOrgName), AvatarURL: logos[o.ID], TotalCents: o.Total}
		out.TopOrganizations = append(out.TopOrganizations, entry)
	}
	// The top-donor totals span every initiative, so a donor who hid their name
	// on any donation is hidden here (#466).
	hidden := s.anonymousLedgerUsers(ctx, userIDs)
	for _, u := range raw.TopIndividuals {
		// ID is omitted: for individuals it is the donor's Auth0 subject.
		entry := models.SponsorEntry{TotalCents: u.Total}
		if hidden(u.ID) {
			entry.Name = anonymousName
			entry.AvatarURL = anonymousAvatarURL()
		} else if user, ok := users[u.ID]; ok {
			// Never show an email as the name (#513).
			entry.Name = cmp.Or(user.PublicName(), anonymousName)
			entry.AvatarURL = user.AvatarURL
		} else {
			entry.Name = anonymousName
		}
		out.TopIndividuals = append(out.TopIndividuals, entry)
	}
	return out, nil
}

// GetPlatformMonthly returns monthly donation buckets for the last 12 months.
func (s *StatisticsService) GetPlatformMonthly(ctx context.Context) (*models.PlatformMonthly, error) {
	ctx, span := statisticsSvcTracer.Start(ctx, "StatisticsService.GetPlatformMonthly")
	defer span.End()

	raw, err := s.ledgerClient.GetPlatformMonthly(ctx, 12)
	if err != nil {
		span.RecordError(err)
		if errors.Is(err, domain.ErrUpstreamUnavailable) {
			return &models.PlatformMonthly{Buckets: []models.MonthlyBucket{}}, nil
		}
		return nil, fmt.Errorf("get platform monthly: %w", err)
	}

	out := &models.PlatformMonthly{Buckets: []models.MonthlyBucket{}}
	for _, b := range raw.Buckets {
		out.Buckets = append(out.Buckets, models.MonthlyBucket{
			Year:          b.Year,
			Month:         b.Month,
			TotalCents:    b.TotalCents,
			Supporters:    b.Supporters,
			NewSupporters: b.NewSupporters,
		})
	}
	return out, nil
}

// GetInvestingCompanies returns the organizations featured on the
// "/for-companies" page, each with its total donation amount from the
// Ledger — the system of record for donations (CF Postgres only persists
// one-time charges; Ledger also captures recurring/subscription charges).
//
// Ledger buckets org donations by domain, or by legacy CF org UUID for rows
// not yet backfilled (#408), so each featured org sums both buckets. Orgs with
// no donations in either bucket are skipped.
func (s *StatisticsService) GetInvestingCompanies(ctx context.Context) ([]models.OrgContribution, error) {
	ctx, span := statisticsSvcTracer.Start(ctx, "StatisticsService.GetInvestingCompanies")
	defer span.End()

	featured := config.FeaturedOrgs()
	keys := make([]string, 0, 2*len(featured))
	for _, f := range featured {
		keys = append(keys, f.Domain)
		if f.LegacyID != "" {
			keys = append(keys, f.LegacyID)
		}
	}

	totals, err := s.ledgerClient.GetOrgDonationTotals(ctx, keys)
	if err != nil {
		span.RecordError(err)
		if errors.Is(err, domain.ErrUpstreamUnavailable) {
			return []models.OrgContribution{}, nil
		}
		return nil, fmt.Errorf("get org donation totals: %w", err)
	}

	out := make([]models.OrgContribution, 0, len(featured))
	for _, f := range featured {
		amount := totals[f.Domain] + totals[f.LegacyID]
		if amount <= 0 {
			continue
		}
		entry := models.OrgContribution{
			OrgID:       f.Domain,
			Name:        f.Name,
			AvatarURL:   f.LogoURL,
			AmountCents: amount,
		}
		if entry.AvatarURL == "" {
			entry.AvatarURL = generatedAvatarURL(entry.OrgID, entry.Name)
		}
		out = append(out, entry)
	}
	return out, nil
}

// GetRecentDonations returns the most recent platform-wide donations enriched
// with donor names and avatars from the CF database.
func (s *StatisticsService) GetRecentDonations(ctx context.Context) (*models.RecentDonationsResponse, error) {
	ctx, span := statisticsSvcTracer.Start(ctx, "StatisticsService.GetRecentDonations")
	defer span.End()

	raw, err := s.ledgerClient.GetPlatformRecentDonations(ctx)
	if err != nil {
		span.RecordError(err)
		if errors.Is(err, domain.ErrUpstreamUnavailable) {
			return &models.RecentDonationsResponse{Data: []models.RecentDonation{}}, nil
		}
		return nil, fmt.Errorf("get platform recent donations: %w", err)
	}

	// Filter to Stripe-originated donations only. Expensify fund allocations and
	// other non-Stripe source types bypass the CF donations table and produce
	// duplicate entries for the same donor/day that do not match initiative Financials.
	// Also deduplicate by TxnID to guard against upstream duplicates.
	seenTxnIDs := make(map[string]struct{}, len(raw))
	uniqueRaw := make([]clients.LedgerRecentDonation, 0, len(raw))
	for _, d := range raw {
		if d.SourceType != domain.LedgerSourceTypeStripe {
			continue
		}
		if d.TxnID != "" {
			if _, exists := seenTxnIDs[d.TxnID]; exists {
				continue
			}
			seenTxnIDs[d.TxnID] = struct{}{}
		}
		uniqueRaw = append(uniqueRaw, d)
	}

	// Collect unique IDs for enrichment to avoid redundant DB work.
	userIDs := make([]string, 0, len(uniqueRaw))
	projectIDs := make([]string, 0, len(uniqueRaw))
	seenUsers := map[string]bool{}
	seenProjects := map[string]bool{}
	// Ledger keys an org by its domain, else its legacy CF org id.
	orgKeys := make([]string, 0, len(uniqueRaw))
	for _, d := range uniqueRaw {
		if d.OrganizationName != "" || d.OrganizationID != "" {
			orgKeys = append(orgKeys, cmp.Or(d.OrganizationDomain, d.OrganizationID))
		}
		if d.OrganizationName != "" || d.OrganizationID != "" {
			// Org donation: the name comes from the Ledger row; nothing to look up.
		} else if d.UserID != "" && !seenUsers[d.UserID] {
			userIDs = append(userIDs, d.UserID)
			seenUsers[d.UserID] = true
		}
		if d.ProjectID != "" && !seenProjects[d.ProjectID] {
			projectIDs = append(projectIDs, d.ProjectID)
			seenProjects[d.ProjectID] = true
		}
	}

	users, err := s.repo.GetUsersByLegacyIDs(ctx, userIDs)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("enrich donor users: %w", err)
	}
	projectNames, err := s.repo.GetInitiativeNamesByIDs(ctx, projectIDs)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("enrich project names: %w", err)
	}

	// The ledger's recent list carries no Stripe IDs to match a row to its CF
	// donation, so a donor with any anonymous donation to the initiative is
	// hidden on all their rows for it (#466).
	hidden := anonymousDonorFilter(ctx, s.privacy, projectIDs)
	logos := orgLogos(ctx, s.orgLogos, orgKeys)

	donations := make([]models.RecentDonation, 0, len(uniqueRaw))
	for _, d := range uniqueRaw {
		// A failed lookup hides every row, including ones without a ledger user ID.
		hide := hidden(d.ProjectID, d.UserID)
		// Deleting an initiative nulls initiative_id on its donations and
		// subscriptions, so their anonymity flags can no longer be found for it.
		// Hide the donor on rows whose initiative is gone rather than risk showing them.
		if _, exists := projectNames[d.ProjectID]; s.privacy != nil && d.ProjectID != "" && !exists {
			hide = true
		}
		entry := models.RecentDonation{
			TxnID:       d.TxnID,
			ProjectID:   d.ProjectID,
			ProjectName: projectNames[d.ProjectID],
			AmountCents: d.Amount,
			TxnDate:     d.TxnDate,
			Category:    d.TxnCategory,
		}
		if d.OrganizationName != "" {
			entry.DonorType = donorTypeOrganization
			entry.DonorName = d.OrganizationName
			entry.DonorAvatarURL = cmp.Or(logos[cmp.Or(d.OrganizationDomain, d.OrganizationID)], generatedAvatarURL(cmp.Or(d.OrganizationDomain, d.OrganizationName), d.OrganizationName))
		} else if d.OrganizationID != "" {
			// An unnamed Ledger org row; the #408 backfill named every legacy one.
			entry.DonorType = donorTypeOrganization
			entry.DonorAvatarURL = logos[d.OrganizationID]
			if !hide {
				entry.DonorName = models.PublicDisplayName(d.SubmitterName)
			}
		} else {
			entry.DonorType = donorTypeIndividual
			if hide {
				entry.DonorName = anonymousName
				entry.DonorAvatarURL = anonymousAvatarURL()
			} else if user, ok := users[d.UserID]; ok {
				// Never show an email as the name (#513).
				entry.DonorName = user.PublicName()
				entry.DonorAvatarURL = user.AvatarURL
			} else {
				entry.DonorName = models.PublicDisplayName(d.SubmitterName)
			}
		}
		if entry.DonorName == "" {
			entry.DonorName = anonymousName
		}
		donations = append(donations, entry)
	}
	return &models.RecentDonationsResponse{Data: donations}, nil
}
