// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package service contains the orchestration layer for the initiatives domain.
package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/gosimple/slug"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain/models"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/infrastructure/clients"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/infrastructure/fga"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"golang.org/x/sync/errgroup"
)

var initiativeSvcTracer = otel.Tracer("initiatives-service")

// allowedContactTypes is the exhaustive set of valid contact_type values.
var allowedContactTypes = map[string]struct{}{
	"primary":        {},
	"secondary":      {},
	"technical_lead": {},
}

// errInvalidSlug rejects slugs that could inject path segments into the
// initiative deep links built from them.
var errInvalidSlug = fmt.Errorf("%w: slug may only contain lowercase letters, digits, hyphens and underscores, and must not start or end with a hyphen or underscore", domain.ErrInvalidInput)

// InitiativeService orchestrates initiative reads and writes.
// Cached financials come from initiative_ledger_stats (CronJob); per-goal
// donated/spent is enriched live from Ledger GetBalance on each detail request.
type InitiativeService struct {
	repo          domain.InitiativeRepository
	userRepo      domain.UserRepository
	ledger        clients.LedgerClient
	stripe        clients.StripeClient
	emailService  domain.EmailService
	reimbursement clients.ReimbursementClient // nil when RS integration is disabled
	fgaPublisher  *fga.Publisher              // nil when FGA_NATS_URL is unset
	affiliation   fga.EntityAffiliationChecker
	projectLookup projectLookup                 // nil when LFX_API_BASE_URL is unset
	roleResolver  fga.EntityRoleResolver        // nil when FGA_NATS_URL is unset
	subRepo       domain.SubscriptionRepository // nil in tests that don't exercise cancellation
	privacy       domain.DonorPrivacyRepository // nil in tests; nil hides no donor
	orgLogos      domain.OrgLogoRepository      // nil in tests; nil shows generated org avatars
	logger        *slog.Logger
}

// SetOrgLogoRepo wires the b2b_org logos shown for org donors (#472).
func (s *InitiativeService) SetOrgLogoRepo(r domain.OrgLogoRepository) {
	s.orgLogos = r
}

// SetDonorPrivacyRepo wires the anonymous-donor lookups used to hide donors on
// sponsor and transaction lists (#466).
func (s *InitiativeService) SetDonorPrivacyRepo(r domain.DonorPrivacyRepository) {
	s.privacy = r
}

// setSponsors flattens each initiative's cached sponsors, hiding donors who
// chose to donate anonymously to it.
func (s *InitiativeService) setSponsors(ctx context.Context, initiatives ...*models.Initiative) {
	ids := make([]string, 0, len(initiatives))
	for _, i := range initiatives {
		if len(i.RawSponsors.Individuals) > 0 {
			ids = append(ids, i.ID)
		}
	}
	hidden := anonymousDonorFilter(ctx, s.privacy, ids)
	for _, i := range initiatives {
		id := i.ID
		i.Sponsors = flattenSponsors(i.RawSponsors, func(ledgerUserID string) bool { return hidden(id, ledgerUserID) })
	}
}

// SetFGAPublisher wires the fga-sync tuple publisher in after construction
// (lfx-crowdfunding#277). A setter rather than a constructor param — the
// constructor is called from many existing tests that don't exercise FGA
// emission; a nil publisher is valid and every emission call becomes a no-op.
// SetEntityRoleResolver wires the entity-writer access check in after
// construction. Left nil, canManage is creator-only.
func (s *InitiativeService) SetEntityRoleResolver(r fga.EntityRoleResolver) {
	s.roleResolver = r
	// The NATS resolver also answers affiliation; resolvers that can't leave
	// the attribution check off, like a nil resolver.
	s.affiliation, _ = r.(fga.EntityAffiliationChecker)
}

// projectLookup answers whether a project may be attributed to at all
// (public and past formation, lfx-crowdfunding#336); see clients.ProjectLookup.
type projectLookup interface {
	IsAttributable(ctx context.Context, uid string) (bool, error)
}

// SetProjectLookup wires the project eligibility lookup in after
// construction. Left nil, project attribution fails closed.
func (s *InitiativeService) SetProjectLookup(p projectLookup) {
	s.projectLookup = p
}

// checkAffiliated enforces that the caller may attribute to a non-personal
// target: a project must be public and past formation, for everyone including
// staff (Doc 11 §2.1), and the caller needs FGA auditor on the target (teams
// and parent/child count). 403 otherwise, 503 on outage. With no checker or
// lookup wired (FGA_NATS_URL / LFX_API_BASE_URL unset) it fails closed with 403.
func (s *InitiativeService) checkAffiliated(ctx context.Context, username string, a models.Attribution) error {
	if a.Type != models.AttributionOrganization && a.Type != models.AttributionProject {
		return nil
	}
	if a.Type == models.AttributionProject {
		if s.projectLookup == nil {
			return fmt.Errorf("%w: cannot verify that project", domain.ErrForbidden)
		}
		ok, err := s.projectLookup.IsAttributable(ctx, a.EntityUID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: that project is not public or is still in formation", domain.ErrForbidden)
		}
	}
	if s.affiliation == nil {
		// Fail closed: without a resolver we cannot verify affiliation.
		return fmt.Errorf("%w: cannot verify affiliation with that %s", domain.ErrForbidden, a.Type)
	}
	ok, err := s.affiliation.IsAffiliated(ctx, a.Type, a.EntityUID, username)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: you are not affiliated with that %s", domain.ErrForbidden, a.Type)
	}
	return nil
}

func (s *InitiativeService) SetFGAPublisher(p *fga.Publisher) {
	s.fgaPublisher = p
}

// SetSubscriptionRepo wires the subscription repository used to cancel an
// initiative's recurring subscriptions when it is declined or hidden. A setter
// for the same reason as SetFGAPublisher: many tests construct the service
// without it.
func (s *InitiativeService) SetSubscriptionRepo(r domain.SubscriptionRepository) {
	s.subRepo = r
}

// NewInitiativeService returns an InitiativeService.
func NewInitiativeService(
	repo domain.InitiativeRepository,
	userRepo domain.UserRepository,
	ledger clients.LedgerClient,
	stripe clients.StripeClient,
	emailService domain.EmailService,
	reimbursement clients.ReimbursementClient,
	logger *slog.Logger,
) *InitiativeService {
	return &InitiativeService{
		repo:          repo,
		userRepo:      userRepo,
		ledger:        ledger,
		stripe:        stripe,
		emailService:  emailService,
		reimbursement: reimbursement,
		logger:        logger,
	}
}

// GetByID retrieves an initiative with goals, financials, and sponsors.
// Per-goal donated/spent is enriched from a live Ledger balance call; Ledger
// unavailability is non-fatal — goals are returned with zero donated/spent.
func (s *InitiativeService) GetByID(ctx context.Context, id string) (*models.Initiative, error) {
	ctx, span := initiativeSvcTracer.Start(ctx, "InitiativeService.GetByID")
	defer span.End()
	span.SetAttributes(attribute.String("initiative.id", id))

	initiative, err := s.repo.GetByID(ctx, id)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("get initiative: %w", err)
	}

	s.setSponsors(ctx, initiative)
	enrichGoalsFromLedger(ctx, s.ledger, initiative)
	return initiative, nil
}

// flattenSponsors merges orgs and individuals from the cached sponsor list into a
// single flat slice sorted by total descending.  Entries with a non-positive
// total are expense-payout recipients, not donors, and are excluded.
// Individuals for which hidden returns true show as "Anonymous" (#466); a nil
// hidden hides nobody.
func flattenSponsors(list models.LedgerSponsorList, hidden func(ledgerUserID string) bool) []models.Sponsor {
	sponsors := make([]models.Sponsor, 0, len(list.Orgs)+len(list.Individuals))
	for _, o := range list.Orgs {
		if o.Total <= 0 {
			continue
		}
		avatarURL := o.AvatarURL
		if avatarURL == "" {
			avatarURL = generatedAvatarURL(o.ID, o.Name)
		}
		sponsors = append(sponsors, models.Sponsor{ID: o.ID, Name: o.Name, AvatarURL: avatarURL, TotalCents: o.Total})
	}
	for _, u := range list.Individuals {
		if u.Total <= 0 {
			continue
		}
		if hidden != nil && hidden(u.ID) {
			sponsors = append(sponsors, models.Sponsor{Name: anonymousName, AvatarURL: anonymousAvatarURL(), TotalCents: u.Total})
			continue
		}
		// A cache row written before #513 can still hold an email as the name.
		name := u.Name
		if models.LooksLikeEmail(name) {
			name = anonymousName
		}
		avatarURL := u.AvatarURL
		if avatarURL == "" {
			avatarURL = generatedAvatarURL(u.ID, name)
		}
		// ID is omitted: for individuals it is the donor's Auth0 subject.
		sponsors = append(sponsors, models.Sponsor{Name: name, AvatarURL: avatarURL, TotalCents: u.Total})
	}
	slices.SortFunc(sponsors, func(a, b models.Sponsor) int {
		return cmp.Compare(b.TotalCents, a.TotalCents) // descending
	})
	return sponsors
}

// CheckPublishedByID verifies that a UUID identifies a published initiative.
// It does not trigger Ledger enrichment — use instead of GetByID when only
// status validation is needed (e.g. the transactions handler).
func (s *InitiativeService) CheckPublishedByID(ctx context.Context, id string) error {
	ctx, span := initiativeSvcTracer.Start(ctx, "InitiativeService.CheckPublishedByID")
	defer span.End()
	span.SetAttributes(attribute.String("initiative.id", id))

	initiative, err := s.repo.GetByID(ctx, id)
	if err != nil {
		span.RecordError(err)
		return fmt.Errorf("get initiative: %w", err)
	}
	if !initiative.Status.EqualFold(models.StatusPublished) {
		return domain.ErrInitiativeNotFound
	}
	return nil
}

// GetIDBySlug returns only the UUID for the given slug (published initiatives only).
// Used by handlers that need to resolve a public slug without triggering Ledger enrichment.
func (s *InitiativeService) GetIDBySlug(ctx context.Context, slug string) (string, error) {
	ctx, span := initiativeSvcTracer.Start(ctx, "InitiativeService.GetIDBySlug")
	defer span.End()
	span.SetAttributes(attribute.String("initiative.slug", slug))

	id, err := s.repo.GetIDBySlug(ctx, slug)
	if err != nil {
		span.RecordError(err)
		return "", fmt.Errorf("get id by slug: %w", err)
	}
	return id, nil
}

// ResolveSlug returns the UUID for the given slug regardless of status.
// Used by admin flows (e.g. approval) where the initiative may not yet be published.
func (s *InitiativeService) ResolveSlug(ctx context.Context, slug string) (string, error) {
	ctx, span := initiativeSvcTracer.Start(ctx, "InitiativeService.ResolveSlug")
	defer span.End()
	span.SetAttributes(attribute.String("initiative.slug", slug))

	id, err := s.repo.ResolveSlug(ctx, slug)
	if err != nil {
		span.RecordError(err)
		return "", fmt.Errorf("resolve slug: %w", err)
	}
	return id, nil
}

// GetBySlug retrieves an initiative by its URL slug, with the same enrichment as GetByID.
func (s *InitiativeService) GetBySlug(ctx context.Context, slug string) (*models.Initiative, error) {
	ctx, span := initiativeSvcTracer.Start(ctx, "InitiativeService.GetBySlug")
	defer span.End()
	span.SetAttributes(attribute.String("initiative.slug", slug))

	initiative, err := s.repo.GetBySlug(ctx, slug)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("get initiative by slug: %w", err)
	}

	s.setSponsors(ctx, initiative)
	enrichGoalsFromLedger(ctx, s.ledger, initiative)
	return initiative, nil
}

// GetOwnerInfoBySlug returns the email and display name of the owner of the initiative
// identified by slug. It uses a single JOIN query — no status filter is applied,
// so it works for initiatives in any status. Intended for M2M callers only.
func (s *InitiativeService) GetOwnerInfoBySlug(ctx context.Context, slug string) (models.OwnerInfo, error) {
	ctx, span := initiativeSvcTracer.Start(ctx, "InitiativeService.GetOwnerInfoBySlug")
	defer span.End()
	span.SetAttributes(attribute.String("initiative.slug", slug))

	info, err := s.repo.GetOwnerInfoBySlug(ctx, slug)
	if err != nil {
		if !errors.Is(err, domain.ErrInitiativeNotFound) {
			span.RecordError(err)
		}
		if errors.Is(err, domain.ErrProfileNotSynced) {
			return models.OwnerInfo{}, fmt.Errorf("%w: initiative owner has no email address set", domain.ErrProfileNotSynced)
		}
		return models.OwnerInfo{}, fmt.Errorf("get owner info by slug: %w", err)
	}
	return info, nil
}

// ListBeneficiaries returns the current beneficiaries of the initiative with the given UUID,
// regardless of initiative status. A non-UUID id is reported as ErrInitiativeNotFound rather
// than reaching the database. Intended for M2M callers (e.g. Reimbursement Service expense
// approval routing).
func (s *InitiativeService) ListBeneficiaries(ctx context.Context, id string) ([]models.BeneficiaryContact, error) {
	ctx, span := initiativeSvcTracer.Start(ctx, "InitiativeService.ListBeneficiaries")
	defer span.End()
	span.SetAttributes(attribute.String("initiative.id", id))

	parsed, err := uuid.Parse(id)
	if err != nil {
		return nil, domain.ErrInitiativeNotFound
	}
	// Query with the canonical form: uuid.Parse also accepts urn:uuid:, braced and
	// 32-hex spellings, and Postgres rejects the urn:uuid: one.
	emails, err := s.repo.ListBeneficiaryEmails(ctx, parsed.String())
	if err != nil {
		if errors.Is(err, domain.ErrInitiativeNotFound) {
			return nil, err
		}
		span.RecordError(err)
		return nil, fmt.Errorf("list beneficiaries: %w", err)
	}
	out := make([]models.BeneficiaryContact, 0, len(emails))
	for _, e := range emails {
		out = append(out, models.BeneficiaryContact{Email: e})
	}
	return out, nil
}

// ListPublished returns the ID and Name of every published initiative.
// Intended for M2M callers (e.g. Reimbursement Service initiative picker).
func (s *InitiativeService) ListPublished(ctx context.Context) ([]models.InitiativeSummary, error) {
	ctx, span := initiativeSvcTracer.Start(ctx, "InitiativeService.ListPublished")
	defer span.End()

	results, err := s.repo.ListPublished(ctx)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("list published initiatives: %w", err)
	}
	return results, nil
}

// GetForUser retrieves an initiative owned by the authenticated caller, by slug or
// UUID, regardless of its status. The public GetByID/GetBySlug path only exposes
// published initiatives to non-approvers, so owners need this identity-scoped read
// to open their own drafts/submitted initiatives from the "My Initiatives" list.
func (s *InitiativeService) GetForUser(ctx context.Context, idOrSlug, callerUsername string) (*models.Initiative, error) {
	ctx, span := initiativeSvcTracer.Start(ctx, "InitiativeService.GetForUser")
	defer span.End()
	span.SetAttributes(attribute.String("initiative.id_or_slug", idOrSlug))

	caller, err := s.userRepo.GetByUsername(ctx, callerUsername)
	if err != nil {
		if errors.Is(err, domain.ErrUserNotFound) {
			// Unknown caller cannot own any initiative.
			return nil, domain.ErrInitiativeNotFound
		}
		span.RecordError(err)
		return nil, err
	}

	var initiative *models.Initiative
	if _, parseErr := uuid.Parse(idOrSlug); parseErr == nil {
		initiative, err = s.repo.GetByID(ctx, idOrSlug)
	} else {
		initiative, err = s.repo.GetBySlug(ctx, idOrSlug)
	}
	if err != nil {
		span.RecordError(err)
		return nil, err
	}

	ok, err := canManage(ctx, s.roleResolver, caller, initiative)
	if err != nil {
		span.RecordError(err)
		return nil, err
	}
	if !ok {
		// Do not leak existence of initiatives the caller cannot manage.
		return nil, domain.ErrInitiativeNotFound
	}

	initiative.IsOwner = initiative.OwnerID == caller.ID
	initiative.Creator = s.creatorName(ctx, initiative.OwnerID, caller)
	s.setSponsors(ctx, initiative)
	enrichGoalsFromLedger(ctx, s.ledger, initiative)
	return initiative, nil
}

// creatorName returns the owner's display name for the manage read, reusing
// the caller when they are the owner. A failed lookup leaves it blank rather
// than failing the read.
func (s *InitiativeService) creatorName(ctx context.Context, ownerID string, caller *models.User) string {
	if ownerID == caller.ID {
		return caller.DisplayName()
	}
	owner, err := s.userRepo.GetByID(ctx, ownerID)
	if err != nil {
		s.logger.WarnContext(ctx, "initiative manage read: owner lookup failed", "error", err)
		return ""
	}
	return owner.DisplayName()
}

// ResolveOwnedInitiativeID resolves a slug or UUID to the initiative's UUID, but
// only if the initiative is owned by the authenticated caller — regardless of its
// status. Mirrors GetForUser's ownership semantics for the transactions endpoint,
// where the public path resolves published-only. Returns ErrInitiativeNotFound for
// unknown callers, missing initiatives, or initiatives the caller does not own.
func (s *InitiativeService) ResolveOwnedInitiativeID(ctx context.Context, idOrSlug, callerUsername string) (string, error) {
	ctx, span := initiativeSvcTracer.Start(ctx, "InitiativeService.ResolveOwnedInitiativeID")
	defer span.End()
	span.SetAttributes(attribute.String("initiative.id_or_slug", idOrSlug))

	caller, err := s.userRepo.GetByUsername(ctx, callerUsername)
	if err != nil {
		if errors.Is(err, domain.ErrUserNotFound) {
			return "", domain.ErrInitiativeNotFound
		}
		span.RecordError(err)
		return "", err
	}

	id := idOrSlug
	if _, parseErr := uuid.Parse(idOrSlug); parseErr != nil {
		// Resolve the slug to a UUID regardless of status.
		id, err = s.repo.ResolveSlug(ctx, idOrSlug)
		if err != nil {
			span.RecordError(err)
			return "", err
		}
	}
	initiative, err := s.repo.GetByID(ctx, id)
	if err != nil {
		span.RecordError(err)
		return "", err
	}

	ok, err := canManage(ctx, s.roleResolver, caller, initiative)
	if err != nil {
		span.RecordError(err)
		return "", err
	}
	if !ok {
		return "", domain.ErrInitiativeNotFound
	}
	return initiative.ID, nil
}

// enrichGoalsFromLedger populates donated_cents/spent_cents on each goal by
// matching the goal name (case-insensitive) against Ledger subTotal categories.
// Ledger uses PascalCase keys ("Mentorship", "BugBounty"); our goal names are
// lowercase ("mentorship", "bugbounty"). Errors are non-fatal — goals keep zero values.
func enrichGoalsFromLedger(ctx context.Context, ledger clients.LedgerClient, initiative *models.Initiative) {
	if len(initiative.Goals) == 0 {
		return
	}
	balance, err := ledger.GetBalance(ctx, initiative.ID)
	// Short-circuit: balance is only dereferenced after the nil err check passes.
	if err != nil || len(balance.SubTotals) == 0 {
		return
	}
	// Build a normalised lookup: lowercase(category) → subTotal
	lookup := make(map[string]*clients.LedgerSubTotal, len(balance.SubTotals))
	for k, v := range balance.SubTotals {
		lookup[strings.ToLower(k)] = v
	}
	for i := range initiative.Goals {
		key := strings.ToLower(strings.ReplaceAll(initiative.Goals[i].Name, "_", ""))
		if sub, ok := lookup[key]; ok {
			donated := sub.Credit
			spent := -sub.Debit // Debit is negative in Ledger; normalize to positive
			initiative.Goals[i].DonatedCents = &donated
			initiative.Goals[i].SpentCents = &spent
		}
	}
}

// List retrieves a filtered, paginated list of initiatives.
func (s *InitiativeService) List(ctx context.Context, filter models.InitiativeFilter) ([]*models.Initiative, *models.PaginationMeta, error) {
	ctx, span := initiativeSvcTracer.Start(ctx, "InitiativeService.List")
	defer span.End()

	initiatives, meta, err := s.repo.List(ctx, filter)
	if err != nil {
		span.RecordError(err)
		return nil, nil, fmt.Errorf("list initiatives: %w", err)
	}
	s.setSponsors(ctx, initiatives...)
	return initiatives, meta, nil
}

// ListByAttribution lists the initiatives attributed to an org or project for
// its lens page, with each owner's display name as Creator (lfx-crowdfunding#452).
// A failed owner lookup leaves Creator blank rather than failing the list.
func (s *InitiativeService) ListByAttribution(ctx context.Context, filter models.InitiativeFilter) ([]*models.Initiative, *models.PaginationMeta, error) {
	ctx, span := initiativeSvcTracer.Start(ctx, "InitiativeService.ListByAttribution")
	defer span.End()

	initiatives, meta, err := s.List(ctx, filter)
	if err != nil {
		span.RecordError(err)
		return nil, nil, err
	}

	ownerIDs := make([]string, 0, len(initiatives))
	seen := map[string]bool{}
	for _, i := range initiatives {
		if i.OwnerID != "" && !seen[i.OwnerID] {
			seen[i.OwnerID] = true
			ownerIDs = append(ownerIDs, i.OwnerID)
		}
	}
	if len(ownerIDs) == 0 {
		return initiatives, meta, nil
	}
	owners, err := s.repo.GetUsersByIDs(ctx, ownerIDs)
	if err != nil {
		span.RecordError(err)
		s.logger.WarnContext(ctx, "initiative lens list: owner lookup failed", "error", err)
		return initiatives, meta, nil
	}
	for _, i := range initiatives {
		if owner, ok := owners[i.OwnerID]; ok {
			i.Creator = owner.DisplayName()
		}
	}
	return initiatives, meta, nil
}

// ListForUser retrieves initiatives owned by the authenticated caller.
func (s *InitiativeService) ListForUser(ctx context.Context, ownerUsername string, filter models.InitiativeFilter) ([]*models.Initiative, *models.PaginationMeta, error) {
	ctx, span := initiativeSvcTracer.Start(ctx, "InitiativeService.ListForUser")
	defer span.End()

	owner, err := s.userRepo.GetByUsername(ctx, ownerUsername)
	if err != nil {
		if errors.Is(err, domain.ErrUserNotFound) {
			limit := filter.Limit
			if limit <= 0 || limit > 100 {
				limit = 20
			}
			offset := filter.Offset
			if offset < 0 {
				offset = 0
			}
			return []*models.Initiative{}, &models.PaginationMeta{Limit: limit, Offset: offset}, nil
		}
		span.RecordError(err)
		return nil, nil, fmt.Errorf("resolve owner: %w", err)
	}

	filter.OwnerID = owner.ID
	initiatives, meta, err := s.repo.List(ctx, filter)
	if err != nil {
		span.RecordError(err)
		return nil, nil, fmt.Errorf("list initiatives for user: %w", err)
	}
	s.setSponsors(ctx, initiatives...)
	return initiatives, meta, nil
}

// Create creates a new initiative owned by the given principal.
func (s *InitiativeService) Create(ctx context.Context, ownerUsername string, input models.InitiativeCreateInput) (*models.Initiative, error) {
	ctx, span := initiativeSvcTracer.Start(ctx, "InitiativeService.Create")
	defer span.End()

	if input.Name == "" {
		return nil, fmt.Errorf("%w: name is required", domain.ErrInvalidInput)
	}
	if utf8.RuneCountInString(input.Description) > 1500 {
		return nil, fmt.Errorf("%w: description must be 1500 characters or fewer", domain.ErrInvalidInput)
	}
	autoSlug := input.Slug == ""
	if autoSlug {
		input.Slug = slug.Make(input.Name)
		if input.Slug == "" {
			return nil, fmt.Errorf("%w: name must contain at least one letter or digit", domain.ErrInvalidInput)
		}
	} else if !slug.IsSlug(input.Slug) {
		return nil, errInvalidSlug
	}
	if input.InitiativeType == "" {
		return nil, fmt.Errorf("%w: initiative_type is required", domain.ErrInvalidInput)
	}
	if !models.ValidInitiativeTypes[input.InitiativeType] {
		return nil, fmt.Errorf("%w: unknown initiative_type %q", domain.ErrInvalidInput, input.InitiativeType)
	}

	// Validate required child-record fields early to produce clear errors before
	// any Stripe or DB calls are made.
	seenGoalNames := make(map[string]struct{}, len(input.Goals))
	for idx, g := range input.Goals {
		if g.Name == "" {
			return nil, fmt.Errorf("%w: goals[%d]: name is required", domain.ErrInvalidInput, idx)
		}
		if _, dup := seenGoalNames[g.Name]; dup {
			return nil, fmt.Errorf("%w: goals[%d]: duplicate goal name %q", domain.ErrInvalidInput, idx, g.Name)
		}
		seenGoalNames[g.Name] = struct{}{}
	}
	for idx, w := range input.CustomWebsites {
		if w.URL == "" {
			return nil, fmt.Errorf("%w: custom_websites[%d]: url is required", domain.ErrInvalidInput, idx)
		}
	}
	seenContactTypes := make(map[string]struct{}, len(input.Contacts))
	for idx, c := range input.Contacts {
		if _, ok := allowedContactTypes[c.ContactType]; !ok {
			return nil, fmt.Errorf("%w: contacts[%d]: contact_type %q must be one of primary, secondary, technical_lead", domain.ErrInvalidInput, idx, c.ContactType)
		}
		if _, dup := seenContactTypes[c.ContactType]; dup {
			return nil, fmt.Errorf("%w: contacts[%d]: duplicate contact_type %q (at most one per type)", domain.ErrInvalidInput, idx, c.ContactType)
		}
		seenContactTypes[c.ContactType] = struct{}{}
	}

	// Validate and default donation_mode.
	if input.DonationMode == "" {
		input.DonationMode = models.DonationModeOpen
	}
	input.DonationMode = models.DonationMode(strings.ToLower(string(input.DonationMode)))
	if !input.DonationMode.IsValid() {
		return nil, fmt.Errorf("%w: invalid donation_mode %q", domain.ErrInvalidInput, input.DonationMode)
	}
	if input.DonationMode == models.DonationModeTiers {
		for idx, t := range input.SponsorshipTiers {
			if t.Name != "" && !models.ValidTierNames[t.Name] {
				return nil, fmt.Errorf("%w: sponsorship_tiers[%d]: invalid tier name %q", domain.ErrInvalidInput, idx, t.Name)
			}
			// Default nil Enabled to true — omitting the field means "enabled".
			if input.SponsorshipTiers[idx].Enabled == nil {
				enabled := true
				input.SponsorshipTiers[idx].Enabled = &enabled
			}
			cleaned := []string{}
			for _, b := range t.Benefits {
				if strings.TrimSpace(b) != "" {
					cleaned = append(cleaned, b)
				}
			}
			input.SponsorshipTiers[idx].Benefits = cleaned
		}
	} else {
		// Open mode: ignore any tiers the caller may have sent.
		input.SponsorshipTiers = nil
	}

	// Validate and default attribution (LFXV2-2956 M1). Omitting attribution
	// defaults to personal — today's behavior. The caller must be
	// affiliated with a non-personal target (checkAffiliated below).
	attribution := models.Attribution{Type: models.AttributionPersonal}
	if input.Attribution != nil {
		attribution = *input.Attribution
	}
	if err := attribution.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %s", domain.ErrInvalidInput, err)
	}
	if input.BenefitProjectUID != "" {
		if _, err := uuid.Parse(input.BenefitProjectUID); err != nil {
			return nil, fmt.Errorf("%w: benefit_project_uid must be a UUID", domain.ErrInvalidInput)
		}
	}

	// Pre-generate the UUID so the same ID is embedded in both the Stripe
	// Product metadata and the DB INSERT — no follow-up UPDATE needed.
	initiativeID := uuid.New().String()
	span.SetAttributes(attribute.String("initiative.id", initiativeID))

	// A slug derived from the name can collide with an existing initiative of
	// the same name; disambiguate it instead of failing. An explicit slug that
	// is taken is rejected with 409 by the unique index on insert.
	// ponytail: check-then-insert race; the loser gets 409 from the index.
	if autoSlug {
		if _, err := s.repo.ResolveSlug(ctx, input.Slug); err == nil {
			input.Slug += "-" + initiativeID[:8]
		} else if !errors.Is(err, domain.ErrInitiativeNotFound) {
			span.RecordError(err)
			return nil, fmt.Errorf("check slug: %w", err)
		}
	}

	// Resolve owner before creating any external resources so we fail fast
	// with a clean error when the user does not exist.
	owner, err := s.userRepo.GetByUsername(ctx, ownerUsername)
	if err != nil {
		if errors.Is(err, domain.ErrUserNotFound) {
			return nil, domain.ErrForbidden
		}
		span.RecordError(err)
		return nil, fmt.Errorf("get owner: %w", err)
	}

	// After the owner lookup so an unknown caller gets 403 without an FGA call
	// (and a resolver outage can't turn that into a 503).
	if err := s.checkAffiliated(ctx, owner.Username, attribution); err != nil {
		return nil, err
	}

	// Create the Stripe Product first. If Stripe is unavailable, the whole
	// creation fails cleanly and no DB row is created.
	productID, err := s.stripe.CreateProduct(ctx, initiativeID, input.Name)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("stripe product: %w", err)
	}

	initiative := &models.Initiative{
		ID:              initiativeID,
		InitiativeType:  input.InitiativeType,
		OwnerID:         owner.ID,
		Name:            input.Name,
		Slug:            input.Slug,
		Description:     input.Description,
		Industry:        input.Industry,
		Color:           input.Color,
		LogoURL:         input.LogoURL,
		WebsiteURL:      input.WebsiteURL,
		CocURL:          input.CocURL,
		AcceptFunding:   input.AcceptFunding,
		Status:          models.StatusSubmitted,
		StripeProductID: productID,
		CiiProjectID:    input.CiiProjectID,
		DonationMode:    input.DonationMode,

		Attribution:       attribution,
		BenefitProjectUID: input.BenefitProjectUID,

		// Entity-only display fields
		EventbriteURL:  input.EventbriteURL,
		ApplicationURL: input.ApplicationURL,
		EventStartDate: input.EventStartDate,
		EventEndDate:   input.EventEndDate,
		Country:        input.Country,
		City:           input.City,
		IsOnline:       input.IsOnline,
	}

	created, err := s.repo.Create(ctx, initiative, input)
	if err != nil {
		span.RecordError(err)
		// Compensating transaction: remove the Stripe Product so Stripe stays in sync.
		// Use a detached context so the cleanup runs even if the request context is cancelled.
		if delErr := s.stripe.DeleteProduct(context.WithoutCancel(ctx), productID); delErr != nil {
			s.logger.Warn("failed to roll back Stripe product after DB insert failure",
				"product_id", productID, "error", delErr)
		}
		return nil, fmt.Errorf("create initiative: %w", err)
	}

	// Notify reviewers that a new initiative has been submitted. Non-fatal.
	// owner is already resolved above — use it directly.
	displayName := owner.Name
	if displayName == "" {
		displayName = owner.Email
	}
	initiativeURL := s.emailService.InitiativeURL(created.Slug)
	approveURL := s.emailService.InitiativeURL(created.Slug) + "/process-approval/approve"
	declineURL := s.emailService.InitiativeURL(created.Slug) + "/process-approval/decline"
	if emailErr := s.emailService.SendProjectForReviewEmail(ctx, displayName, owner.Email, created.Name, initiativeURL, approveURL, declineURL); emailErr != nil {
		s.logger.WarnContext(ctx, "initiative create: failed to send for-review notification",
			"initiative_id", created.ID, "error", emailErr)
	}
	s.syncFGAAccess(ctx, created, owner.Username)
	return created, nil
}

// Update applies changes to an existing initiative, enforcing owner authorisation.
func (s *InitiativeService) Update(ctx context.Context, id, callerUsername string, input models.InitiativeUpdateInput) (*models.Initiative, error) {
	ctx, span := initiativeSvcTracer.Start(ctx, "InitiativeService.Update")
	defer span.End()
	span.SetAttributes(attribute.String("initiative.id", id))

	existing, err := s.repo.GetByID(ctx, id)
	if err != nil {
		span.RecordError(err)
		return nil, err
	}

	caller, err := s.userRepo.GetByUsername(ctx, callerUsername)
	if err != nil {
		if errors.Is(err, domain.ErrUserNotFound) {
			// Unknown caller cannot own any initiative.
			return nil, domain.ErrForbidden
		}
		span.RecordError(err)
		return nil, err
	}
	ok, err := canManage(ctx, s.roleResolver, caller, existing)
	if err != nil {
		span.RecordError(err)
		return nil, err
	}
	if !ok {
		// Do not leak existence of initiatives the caller cannot manage.
		return nil, domain.ErrInitiativeNotFound
	}

	cancelSubs := false
	if input.Name != nil {
		existing.Name = *input.Name
	}
	if input.Slug != nil {
		// Only a changed slug is validated, so an unchanged legacy slug does
		// not block other edits.
		if *input.Slug != existing.Slug && !slug.IsSlug(*input.Slug) {
			return nil, errInvalidSlug
		}
		existing.Slug = *input.Slug
	}
	if input.Status != nil {
		if err := validateOwnerStatusTransition(existing.Status, *input.Status); err != nil {
			return nil, err
		}
		existing.Status = *input.Status
		cancelSubs = existing.Status.EqualFold(models.StatusDeclined) || existing.Status.EqualFold(models.StatusHidden)
	}
	if input.Description != nil {
		if utf8.RuneCountInString(*input.Description) > 1500 {
			return nil, fmt.Errorf("%w: description must be 1500 characters or fewer", domain.ErrInvalidInput)
		}
		existing.Description = *input.Description
	}
	if input.Industry != nil {
		existing.Industry = *input.Industry
	}
	if input.Color != nil {
		existing.Color = *input.Color
	}
	if input.LogoURL != nil {
		existing.LogoURL = *input.LogoURL
	}
	if input.WebsiteURL != nil {
		existing.WebsiteURL = *input.WebsiteURL
	}
	if input.CocURL != nil {
		existing.CocURL = *input.CocURL
	}
	if input.AcceptFunding != nil {
		existing.AcceptFunding = *input.AcceptFunding
	}
	if input.CiiProjectID != nil {
		existing.CiiProjectID = *input.CiiProjectID
	}
	// Attribution has its own creator-guarded route (lfx-crowdfunding#342).
	if input.Attribution != nil {
		return nil, fmt.Errorf("%w: attribution is changed via PUT /initiatives/{id}/attribution", domain.ErrInvalidInput)
	}
	if input.BenefitProjectUID != nil {
		if *input.BenefitProjectUID != "" {
			if _, err := uuid.Parse(*input.BenefitProjectUID); err != nil {
				return nil, fmt.Errorf("%w: benefit_project_uid must be a UUID", domain.ErrInvalidInput)
			}
		}
		existing.BenefitProjectUID = *input.BenefitProjectUID
	}

	if input.EventbriteURL != nil {
		existing.EventbriteURL = *input.EventbriteURL
	}
	if input.ApplicationURL != nil {
		existing.ApplicationURL = *input.ApplicationURL
	}
	if input.EventStartDate != nil {
		existing.EventStartDate = input.EventStartDate
	}
	if input.EventEndDate != nil {
		existing.EventEndDate = input.EventEndDate
	}
	if input.Country != nil {
		existing.Country = *input.Country
	}
	if input.City != nil {
		existing.City = *input.City
	}
	if input.IsOnline != nil {
		existing.IsOnline = *input.IsOnline
	}
	if input.DonationMode != nil {
		normalizedMode := models.DonationMode(strings.ToLower(string(*input.DonationMode)))
		if !normalizedMode.IsValid() {
			return nil, fmt.Errorf("%w: invalid donation_mode %q", domain.ErrInvalidInput, *input.DonationMode)
		}
		existing.DonationMode = normalizedMode
	}
	// Open-mode invariant: tiers must never be written when mode is open.
	// Always force-clear when mode is open, regardless of whether it just changed
	// or was already open — this also discards tiers sent by accident.
	if existing.DonationMode == models.DonationModeOpen {
		input.SponsorshipTiers = []models.SponsorshipTierInput{}
	}

	// Validate required child-record fields before any DB calls.
	seenGoalNames := make(map[string]struct{}, len(input.Goals))
	for idx, g := range input.Goals {
		if g.Name == "" {
			return nil, fmt.Errorf("%w: goals[%d]: name is required", domain.ErrInvalidInput, idx)
		}
		if _, dup := seenGoalNames[g.Name]; dup {
			return nil, fmt.Errorf("%w: goals[%d]: duplicate goal name %q", domain.ErrInvalidInput, idx, g.Name)
		}
		seenGoalNames[g.Name] = struct{}{}
	}
	for idx, w := range input.CustomWebsites {
		if w.URL == "" {
			return nil, fmt.Errorf("%w: custom_websites[%d]: url is required", domain.ErrInvalidInput, idx)
		}
	}
	seenContactTypes := make(map[string]struct{}, len(input.Contacts))
	for idx, c := range input.Contacts {
		if _, ok := allowedContactTypes[c.ContactType]; !ok {
			return nil, fmt.Errorf("%w: contacts[%d]: contact_type %q must be one of primary, secondary, technical_lead", domain.ErrInvalidInput, idx, c.ContactType)
		}
		if _, dup := seenContactTypes[c.ContactType]; dup {
			return nil, fmt.Errorf("%w: contacts[%d]: duplicate contact_type %q (at most one per type)", domain.ErrInvalidInput, idx, c.ContactType)
		}
		seenContactTypes[c.ContactType] = struct{}{}
	}
	if existing.DonationMode == models.DonationModeTiers {
		for idx, t := range input.SponsorshipTiers {
			if t.Name != "" && !models.ValidTierNames[t.Name] {
				return nil, fmt.Errorf("%w: sponsorship_tiers[%d]: invalid tier name %q", domain.ErrInvalidInput, idx, t.Name)
			}
			// Default nil Enabled to true — omitting the field means "enabled".
			if input.SponsorshipTiers[idx].Enabled == nil {
				enabled := true
				input.SponsorshipTiers[idx].Enabled = &enabled
			}
			cleaned := []string{}
			for _, b := range t.Benefits {
				if strings.TrimSpace(b) != "" {
					cleaned = append(cleaned, b)
				}
			}
			input.SponsorshipTiers[idx].Benefits = cleaned
		}
	}

	existing.UpdatedBy = callerUsername
	// Cancel before the status write: a failure aborts the change so it can be
	// retried (cancellation is idempotent), instead of leaving donors billed.
	if cancelSubs {
		if err := s.cancelInitiativeSubscriptions(ctx, id); err != nil {
			span.RecordError(err)
			return nil, err
		}
	}

	updated, err := s.repo.Update(ctx, existing, input)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("update initiative: %w", err)
	}
	// Sync beneficiaries and policy with the Reimbursement Service.
	// Non-fatal; only takes effect when the initiative is published.
	s.syncReimbursementPolicy(ctx, updated)
	// Covers the published/hidden toggle. Publish the creator as owner, not the
	// caller: a writer's edit must not overwrite the owner tuple (syncFGAAccess
	// full-syncs it).
	ownerUsername, err := s.ownerUsername(ctx, existing.OwnerID, caller)
	if err != nil {
		s.logger.WarnContext(ctx, "fga sync: skipped, owner lookup failed",
			"initiative_id", updated.ID, "error", err)
		return updated, nil
	}
	s.syncFGAAccess(ctx, updated, ownerUsername)
	return updated, nil
}

// UpdateAttribution moves an initiative to a new attribution
// (lfx-crowdfunding#342). Creator-only (Heimdall checks owner too), only
// while the initiative is submitted (decided 2026-10-12: a published
// initiative is never re-attributed), and to an org or project the creator
// is affiliated with. Every call counts as a change, so the affiliation check
// always runs, matching the gateway's check on the body.
func (s *InitiativeService) UpdateAttribution(ctx context.Context, id, callerUsername string, a models.Attribution) (*models.Initiative, error) {
	ctx, span := initiativeSvcTracer.Start(ctx, "InitiativeService.UpdateAttribution")
	defer span.End()
	span.SetAttributes(attribute.String("initiative.id", id))

	if err := a.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %s", domain.ErrInvalidInput, err)
	}

	existing, err := s.repo.GetByID(ctx, id)
	if err != nil {
		span.RecordError(err)
		return nil, err
	}

	caller, err := s.userRepo.GetByUsername(ctx, callerUsername)
	if err != nil {
		if errors.Is(err, domain.ErrUserNotFound) {
			// Neither creator nor writer: same 404 as the manage read.
			return nil, domain.ErrInitiativeNotFound
		}
		span.RecordError(err)
		return nil, err
	}
	if existing.OwnerID != caller.ID {
		// Writers may know the initiative exists; anyone else gets 404.
		ok, err := canManage(ctx, s.roleResolver, caller, existing)
		if err != nil {
			span.RecordError(err)
			return nil, err
		}
		if !ok {
			return nil, domain.ErrInitiativeNotFound
		}
		return nil, fmt.Errorf("%w: only the creator can change attribution", domain.ErrForbidden)
	}

	if !existing.Status.EqualFold(models.StatusSubmitted) {
		return nil, fmt.Errorf("%w: attribution can only be changed while the initiative is submitted, not %q",
			domain.ErrInvalidInput, existing.Status)
	}
	if err := s.checkAffiliated(ctx, caller.Username, a); err != nil {
		return nil, err
	}

	// Writes only the attribution columns, guarded on status in SQL, so an
	// approval between the read above and this write isn't overwritten.
	if err := s.repo.UpdateAttribution(ctx, id, a, callerUsername); err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("update initiative attribution: %w", err)
	}
	updated, err := s.repo.GetByID(ctx, id)
	if err != nil {
		span.RecordError(err)
		return nil, err
	}
	// Re-parents the FGA tuples; the caller is the creator, so the owner stays.
	s.syncFGAAccess(ctx, updated, caller.Username)
	return updated, nil
}

// ownerUsername returns the username of the initiative's creator, avoiding a
// lookup when the caller is the creator.
func (s *InitiativeService) ownerUsername(ctx context.Context, ownerID string, caller *models.User) (string, error) {
	if ownerID == caller.ID {
		return caller.Username, nil
	}
	owner, err := s.userRepo.GetByID(ctx, ownerID)
	if err != nil {
		return "", err
	}
	return owner.Username, nil
}

// ProcessApproval updates an initiative's status based on the given approval action.
// ApprovalActionApprove transitions the initiative to StatusPublished;
// ApprovalActionDecline transitions it to StatusDeclined.
func (s *InitiativeService) ProcessApproval(ctx context.Context, initiativeID string, action models.InitiativeApprovalAction) (*models.Initiative, error) {
	ctx, span := initiativeSvcTracer.Start(ctx, "InitiativeService.ProcessApproval")
	defer span.End()
	span.SetAttributes(attribute.String("initiative.id", initiativeID))

	// Validate action at the service boundary so the method is self-contained.
	if _, err := models.ParseApprovalAction(string(action)); err != nil {
		return nil, fmt.Errorf("%w: %s", domain.ErrInvalidInput, err)
	}

	initiative, err := s.repo.GetByID(ctx, initiativeID)
	if err != nil {
		span.RecordError(err)
		return nil, err
	}

	// Guard: only initiatives in a reviewable state can be approved or declined.
	// Use EqualFold to handle any casing stored by earlier writes.
	if !initiative.Status.EqualFold(models.StatusSubmitted) && !initiative.Status.EqualFold(models.StatusPending) {
		return nil, fmt.Errorf("%w: initiative with status %q cannot be approved or declined",
			domain.ErrInvalidInput, initiative.Status)
	}

	switch action {
	case models.ApprovalActionApprove:
		initiative.Status = models.StatusPublished
	case models.ApprovalActionDecline:
		if err := s.cancelInitiativeSubscriptions(ctx, initiativeID); err != nil {
			span.RecordError(err)
			return nil, err
		}
		initiative.Status = models.StatusDeclined
	}

	processed, err := s.repo.Update(ctx, initiative, models.InitiativeUpdateInput{})
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("update initiative: %w", err)
	}

	// Notify the initiative owner by email. Errors are non-fatal — log at WARN and continue.
	owner, ownerErr := s.userRepo.GetByID(ctx, processed.OwnerID)
	if ownerErr != nil {
		s.logger.WarnContext(ctx, "initiative approval: could not fetch owner for email notification",
			"initiative_id", initiativeID, "owner_id", processed.OwnerID, "error", ownerErr)
	}
	// FGA sync needs the owner username, so it rides on the same best-effort
	// lookup as the email notification. A lookup failure here (rare — the
	// owner row disappearing between Update and this GetByID) skips both;
	// the reconcile CronJob (fga-backfill, run on a schedule) requeries
	// owners directly and republishes on its next pass, so this doesn't
	// leave the tuple permanently missing.
	if owner != nil {
		s.syncFGAAccess(ctx, processed, owner.Username)
		displayName := owner.Name
		if displayName == "" {
			displayName = owner.Email
		}
		initiativeURL := s.emailService.InitiativeURL(processed.Slug)
		switch action {
		case models.ApprovalActionApprove:
			if emailErr := s.emailService.SendProjectApprovedEmail(ctx, owner.Email, displayName, processed.Name, initiativeURL); emailErr != nil {
				s.logger.WarnContext(ctx, "initiative approval: failed to send approved email",
					"initiative_id", initiativeID, "error", emailErr)
			}
		case models.ApprovalActionDecline:
			if emailErr := s.emailService.SendProjectDeclinedEmail(ctx, owner.Email, displayName, processed.Name, initiativeURL); emailErr != nil {
				s.logger.WarnContext(ctx, "initiative approval: failed to send declined email",
					"initiative_id", initiativeID, "error", emailErr)
			}
		}
	}

	// On approval the initiative is now published — sync to the Reimbursement
	// Service so beneficiaries are added to the Expensify policy immediately.
	// Not called on decline: syncReimbursementPolicy's published guard would be a
	// no-op, but calling it is misleading at the call site.
	if action == models.ApprovalActionApprove {
		s.syncReimbursementPolicy(ctx, processed)
	}
	return processed, nil
}

// cancelSubscriptionConcurrency bounds in-flight Stripe cancellations per page.
const cancelSubscriptionConcurrency = 8

// cancelInitiativeSubscriptions cancels every non-canceled subscription on the
// initiative in Stripe and marks it canceled locally. Idempotent: a subscription
// already gone from Stripe (missing, or terminal such as incomplete_expired) is
// just marked canceled.
func (s *InitiativeService) cancelInitiativeSubscriptions(ctx context.Context, initiativeID string) error {
	if s.subRepo == nil {
		return nil
	}
	// Page through everything; cancelled rows stay in the list (no status filter)
	// so offsets don't shift while we update.
	for offset := 0; ; offset += 100 {
		subs, _, err := s.subRepo.ListByInitiative(ctx, initiativeID, models.SubscriptionFilter{Limit: 100, Offset: offset})
		if err != nil {
			return fmt.Errorf("list subscriptions: %w", err)
		}
		// Bounded parallelism: sequential Stripe + DB round trips for a full page
		// can outlast the request deadline.
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(cancelSubscriptionConcurrency)
		for i := range subs {
			sub := subs[i]
			if sub.Status == models.SubscriptionStatusCanceled {
				continue
			}
			g.Go(func() error {
				// No Stripe ID (legacy/incomplete row): nothing to cancel remotely,
				// and Stripe rejects an empty ID, which would block the status change.
				if sub.StripeSubscriptionID != "" {
					if err := s.stripe.CancelSubscription(gctx, sub.StripeSubscriptionID); err != nil && !isStripeSubscriptionGone(err) {
						return fmt.Errorf("cancel stripe subscription %s: %w", sub.StripeSubscriptionID, err)
					}
				}
				sub.Status = models.SubscriptionStatusCanceled
				if _, err := s.subRepo.Update(gctx, &sub); err != nil {
					return fmt.Errorf("mark subscription %s canceled: %w", sub.ID, err)
				}
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return err
		}
		if len(subs) < 100 {
			return nil
		}
	}
}

// validateOwnerStatusTransition validates status changes requested through owner
// update flows. The permitted transitions are:
//
//	submitted  → pending | declined
//	pending    → declined
//	published  → hidden
//	hidden     → published
func validateOwnerStatusTransition(from, to models.InitiativeStatus) error {
	if !to.IsValid() {
		return fmt.Errorf("%w: unknown status %q", domain.ErrInvalidInput, to)
	}

	allowed := map[models.InitiativeStatus][]models.InitiativeStatus{
		models.StatusSubmitted: {models.StatusPending, models.StatusDeclined},
		models.StatusPending:   {models.StatusDeclined},
		models.StatusPublished: {models.StatusHidden},
		models.StatusHidden:    {models.StatusPublished},
	}
	for _, permitted := range allowed[from] {
		if to.EqualFold(permitted) {
			return nil
		}
	}

	return fmt.Errorf("%w: status transition %q -> %q is not permitted for owners",
		domain.ErrForbidden, from, to)
}

// LedgerUserID returns the userID the Ledger stores this caller's transactions under.
// Ledger rows are keyed by users.legacy_user_id (the Auth0 subject, e.g. auth0|abc123),
// but Heimdall-minted tokens carry the plain LF username as their subject, so the JWT
// subject can no longer be used as the Ledger key directly. Falls back to the subject
// when the caller has no legacy_user_id or no CF user row, which preserves the previous
// behaviour for Auth0 tokens and for users created after the migration.
func (s *InitiativeService) LedgerUserID(ctx context.Context, username, subject string) string {
	if username == "" {
		return subject
	}
	user, err := s.userRepo.GetByUsername(ctx, username)
	if err != nil && !errors.Is(err, domain.ErrUserNotFound) {
		// A transient failure here makes a Heimdall caller's history come back empty
		// (the plain-username subject matches no Ledger rows), so leave a trace.
		s.logger.WarnContext(ctx, "ledger user id lookup failed; falling back to token subject", "error", err)
	}
	if err != nil || user == nil || strings.TrimSpace(user.LegacyUserID) == "" {
		return subject
	}
	return strings.TrimSpace(user.LegacyUserID)
}

// GetMyTransactions fetches transactions for the given initiative that belong to the
// specified user (identified by their Auth0 subject / legacy_user_id). The userID
// filter is forwarded to the Ledger API. If the Ledger returns rows that belong to
// other users the param was ignored server-side — the request fails rather than
// returning incorrect pagination metadata. The same negative-donation post-processing
// applied by GetTransactions is also applied here.
func (s *InitiativeService) GetMyTransactions(ctx context.Context, initiativeID, userID, txnType string, subscriptionOnly bool, limit, offset int) (*models.TransactionList, error) {
	ctx, span := initiativeSvcTracer.Start(ctx, "InitiativeService.GetMyTransactions")
	defer span.End()

	list, err := s.ledger.GetTransactions(ctx, clients.TransactionFilter{
		ProjectID:        initiativeID,
		TxnType:          txnType,
		UserID:           userID,
		SubscriptionOnly: subscriptionOnly,
		Limit:            limit,
		Offset:           offset,
	})
	if err != nil {
		return nil, err
	}

	// Detect whether the Ledger API applied the userID filter server-side.
	// If any returned row belongs to a different user the param was ignored and
	// we cannot produce a valid TotalCount — fail rather than expose another
	// user's contributions or return misleading pagination metadata.
	for _, t := range list.Data {
		if t.LedgerUserID != userID {
			span.RecordError(fmt.Errorf("ledger returned foreign rows for userID filter"))
			return nil, fmt.Errorf(
				"ledger returned rows for other users (server-side userID filtering unavailable): %w",
				domain.ErrUpstreamUnavailable,
			)
		}
	}

	// The Ledger stores some grant disbursements as credit-type rows with
	// negative amounts. Apply the same post-processing as GetTransactions so
	// both endpoints have identical transaction-type semantics.
	if txnType == models.TransactionTypeDonation {
		fullPageLen := len(list.Data)
		hasMorePages := list.TotalCount > offset+fullPageLen

		kept := list.Data[:0]
		for _, t := range list.Data {
			if t.AmountCents > 0 {
				kept = append(kept, t)
			}
		}
		dropped := len(list.Data) - len(kept)
		list.Data = kept
		list.TotalCount = clampFilteredTotalCount(list.TotalCount, dropped, offset, limit, len(kept), hasMorePages)
	}

	markOwnLedgerRows(ctx, s.privacy, list.Data)
	enrichTransactionsFromDB(ctx, s.repo, s.orgLogos, list.Data, false)
	if initiatives, nameErr := s.repo.GetInitiativesByIDs(ctx, []string{initiativeID}); nameErr == nil {
		if ini, ok := initiatives[initiativeID]; ok {
			for i := range list.Data {
				list.Data[i].InitiativeName = ini.Name
			}
		}
	}
	list.ResponseType = models.TransactionResponseTypeList
	return list, nil
}

// GetTransactions fetches transactions from Ledger and enriches each with donor
// name and avatar from the CF DB (users / organizations tables).
// When no CF DB record matches, a generated avatar URL is returned as fallback.
func (s *InitiativeService) GetTransactions(ctx context.Context, initiativeID, txnType string, subscriptionOnly bool, limit, offset int) (*models.TransactionList, error) {
	ctx, span := initiativeSvcTracer.Start(ctx, "InitiativeService.GetTransactions")
	defer span.End()

	list, err := s.ledger.GetTransactions(ctx, clients.TransactionFilter{
		ProjectID:        initiativeID,
		TxnType:          txnType,
		SubscriptionOnly: subscriptionOnly,
		Limit:            limit,
		Offset:           offset,
	})
	if err != nil {
		return nil, err
	}

	// The Ledger stores some grant disbursements as credit-type rows with
	// negative amounts (e.g. SOS pays grants out of its fund). These are not
	// donations and must not appear in the "Donations received" table.
	if txnType == models.TransactionTypeDonation {
		fullPageLen := len(list.Data) // capture before filtering
		// If TotalCount > offset+fullPageLen the Ledger signalled more pages.
		hasMorePages := list.TotalCount > offset+fullPageLen

		kept := list.Data[:0]
		for _, t := range list.Data {
			if t.AmountCents > 0 {
				kept = append(kept, t)
			}
		}
		dropped := len(list.Data) - len(kept)
		list.Data = kept
		list.TotalCount = clampFilteredTotalCount(list.TotalCount, dropped, offset, limit, len(kept), hasMorePages)
	}

	markPublicLedgerRows(ctx, s.privacy, list.Data)
	enrichTransactionsFromDB(ctx, s.repo, s.orgLogos, list.Data, true)
	if initiatives, nameErr := s.repo.GetInitiativesByIDs(ctx, []string{initiativeID}); nameErr == nil {
		if ini, ok := initiatives[initiativeID]; ok {
			for i := range list.Data {
				list.Data[i].InitiativeName = ini.Name
			}
		}
	}
	list.ResponseType = models.TransactionResponseTypeList
	return list, nil
}

// GetCategoryTransactions returns positive credit transactions for the given
// category, split into organization and individual donor slices.
func (s *InitiativeService) GetCategoryTransactions(ctx context.Context, initiativeID, txnType, categoryType string, subscriptionOnly bool, limit, offset int) (*models.CategorizedTransactions, error) {
	ctx, span := initiativeSvcTracer.Start(ctx, "InitiativeService.GetCategoryTransactions")
	defer span.End()

	// Filter by category in the Ledger (case-insensitive there) so pages and
	// total_count cover only this category rather than a page of all donations.
	list, err := s.ledger.GetTransactions(ctx, clients.TransactionFilter{
		ProjectID:        initiativeID,
		TxnType:          txnType,
		TxnCategory:      categoryType,
		SubscriptionOnly: subscriptionOnly,
		Limit:            limit,
		Offset:           offset,
	})
	if err != nil {
		return nil, err
	}

	markPublicLedgerRows(ctx, s.privacy, list.Data)
	enrichTransactionsFromDB(ctx, s.repo, s.orgLogos, list.Data, true)
	if initiatives, nameErr := s.repo.GetInitiativesByIDs(ctx, []string{initiativeID}); nameErr == nil {
		if ini, ok := initiatives[initiativeID]; ok {
			for i := range list.Data {
				list.Data[i].InitiativeName = ini.Name
			}
		}
	}

	out := &models.CategorizedTransactions{}
	fullPageLen := len(list.Data)
	hasMorePages := list.TotalCount > offset+fullPageLen
	dropped := 0
	for _, txn := range list.Data {
		if txn.AmountCents <= 0 {
			dropped++
			continue
		}
		if categoryType != "" && !strings.EqualFold(strings.TrimSpace(txn.Category), categoryType) {
			dropped++
			continue
		}
		if txn.DonorType == donorTypeOrganization {
			out.OrganizationTransactions = append(out.OrganizationTransactions, txn)
			continue
		}
		out.IndividualTransactions = append(out.IndividualTransactions, txn)
	}

	kept := len(out.OrganizationTransactions) + len(out.IndividualTransactions)
	out.TotalCount = clampFilteredTotalCount(list.TotalCount, dropped, offset, limit, kept, hasMorePages)
	out.Limit = limit
	out.Offset = offset
	out.ResponseType = models.TransactionResponseTypeCategorized

	return out, nil
}

// GetMyDonationStats returns the caller's donation total and the number of initiatives
// they have donated to, aggregated by the Ledger over the same credit rows that
// GET /crowdfunding/me/donations lists.
func (s *InitiativeService) GetMyDonationStats(ctx context.Context, userID string) (*models.DonationStats, error) {
	ctx, span := initiativeSvcTracer.Start(ctx, "InitiativeService.GetMyDonationStats")
	defer span.End()

	b, err := s.ledger.GetUserBalance(ctx, userID)
	if err != nil {
		return nil, err
	}
	return &models.DonationStats{TotalDonatedCents: b.TotalCreditCents, InitiativesSupported: b.ProjectsSupported}, nil
}

// GetAllMyTransactions fetches all transactions for the authenticated user across
// every initiative by omitting the projectID filter on the Ledger API.
// initiative_name is enriched per-item from the CF DB using the projectID returned
// by each Ledger row.
func (s *InitiativeService) GetAllMyTransactions(ctx context.Context, userID, txnType string, subscriptionOnly bool, limit, offset int) (*models.TransactionList, error) {
	ctx, span := initiativeSvcTracer.Start(ctx, "InitiativeService.GetAllMyTransactions")
	defer span.End()

	list, err := s.ledger.GetTransactions(ctx, clients.TransactionFilter{
		TxnType:          txnType,
		UserID:           userID,
		SubscriptionOnly: subscriptionOnly,
		Limit:            limit,
		Offset:           offset,
	})
	if err != nil {
		return nil, err
	}

	// Detect whether the Ledger API applied the userID filter server-side.
	// If any returned row belongs to a different user the param was ignored and
	// we cannot produce valid results — fail rather than expose another user's
	// transactions or return misleading pagination metadata.
	for _, t := range list.Data {
		if t.LedgerUserID != userID {
			span.RecordError(fmt.Errorf("ledger returned foreign rows for userID filter"))
			return nil, fmt.Errorf(
				"ledger returned rows for other users (server-side userID filtering unavailable): %w",
				domain.ErrUpstreamUnavailable,
			)
		}
	}

	// The Ledger stores some grant disbursements as credit-type rows with negative
	// amounts. Exclude them when type=donation, matching GetTransactions and
	// GetMyTransactions semantics.
	if txnType == models.TransactionTypeDonation {
		fullPageLen := len(list.Data)
		hasMorePages := list.TotalCount > offset+fullPageLen

		kept := list.Data[:0]
		for _, t := range list.Data {
			if t.AmountCents > 0 {
				kept = append(kept, t)
			}
		}
		dropped := len(list.Data) - len(kept)
		list.Data = kept
		list.TotalCount = clampFilteredTotalCount(list.TotalCount, dropped, offset, limit, len(kept), hasMorePages)
	}

	markOwnLedgerRows(ctx, s.privacy, list.Data)
	enrichTransactionsFromDB(ctx, s.repo, s.orgLogos, list.Data, false)

	for i := range list.Data {
		list.Data[i].InitiativeID = list.Data[i].LedgerProjectID
	}

	// Collect unique project IDs from the page, then batch-fetch initiative names.
	projectIDs := make([]string, 0, len(list.Data))
	seen := map[string]bool{}
	for _, t := range list.Data {
		if t.LedgerProjectID != "" && !seen[t.LedgerProjectID] {
			seen[t.LedgerProjectID] = true
			projectIDs = append(projectIDs, t.LedgerProjectID)
		}
	}
	if len(projectIDs) > 0 {
		initiatives, batchErr := s.repo.GetInitiativesByIDs(ctx, projectIDs)
		if batchErr != nil {
			slog.WarnContext(ctx, "failed to look up initiative names", "error", batchErr)
		} else {
			for i := range list.Data {
				if ini, ok := initiatives[list.Data[i].LedgerProjectID]; ok {
					list.Data[i].InitiativeName = ini.Name
				}
			}
		}
	}

	list.ResponseType = models.TransactionResponseTypeList

	return list, nil
}

// clampFilteredTotalCount adjusts a paginated total after page-level filtering so
// callers can continue paging when more upstream pages are available.
func clampFilteredTotalCount(totalCount, dropped, offset, limit, kept int, hasMorePages bool) int {
	adjusted := totalCount - dropped
	minTotal := offset + kept
	if hasMorePages && kept == 0 {
		minTotal = offset + limit + 1
	}
	if adjusted < minTotal {
		adjusted = minTotal
	}
	return adjusted
}

// syncReimbursementPolicy upserts the initiative's policy in the Reimbursement
// Service. It is a no-op when the RS client is disabled or the initiative is not
// published. The sync runs in a background goroutine so RS latency (or
// unavailability) never blocks the user-facing update/approval response. The RS
// client's own timeout (10 s) bounds how long the goroutine can run.
func (s *InitiativeService) syncReimbursementPolicy(ctx context.Context, initiative *models.Initiative) {
	if s.reimbursement == nil {
		return
	}
	// Guard before the DB lookup — unpublished initiatives are never synced.
	if !initiative.Status.EqualFold(models.StatusPublished) {
		return
	}
	// Snapshot the initiative before launching the goroutine to avoid data races
	// if the caller or another goroutine mutates the struct after this returns.
	snap := *initiative
	// Use a detached context so the goroutine is not cancelled when the HTTP
	// request that triggered this call completes.
	detached := context.WithoutCancel(ctx)
	go func() {
		owner, err := s.userRepo.GetByID(detached, snap.OwnerID)
		if err != nil {
			s.logger.WarnContext(detached, "reimbursement sync: could not fetch owner",
				"initiative_id", snap.ID, "owner_id", snap.OwnerID, "error", err)
			return
		}
		if syncErr := s.reimbursement.SyncPolicy(detached, &snap, owner); syncErr != nil {
			s.logger.WarnContext(detached, "reimbursement sync: failed to sync policy",
				"initiative_id", snap.ID, "error", syncErr)
		}
	}()
}

// syncFGAAccess publishes the initiative's current owner/attribution/published
// state to fga-sync as a full update_access sync (lfx-crowdfunding#277).
// Best-effort: a missed or out-of-order publish self-heals on the fga-reconcile
// CronJob's next pass (fga-backfill's Syncer), which republishes every
// initiative's current DB state through this same fga.InitiativeAccess shape,
// overwriting whatever a stale message left behind.
//
// Called synchronously (not in a goroutine) so that same-request updates to
// the same initiative publish in commit order — e.g. approve-then-hide can no
// longer race and land as hide-then-approve on the wire. nats.Conn.Publish
// only appends to the client's local buffer, it doesn't wait on the network,
// so this doesn't add real latency to the caller.
// Cross-pod ordering (two API pods handling near-simultaneous updates to the
// same initiative) is still possible; the reconcile CronJob is the upgrade
// path if that's ever observed in practice.
func (s *InitiativeService) syncFGAAccess(ctx context.Context, initiative *models.Initiative, ownerUsername string) {
	if s.fgaPublisher == nil {
		return
	}
	access := fga.InitiativeAccess{
		UID:           initiative.ID,
		OwnerUsername: ownerUsername,
		Attribution:   initiative.Attribution,
		Published:     initiative.Status.EqualFold(models.StatusPublished),
	}
	if err := s.fgaPublisher.UpdateAccess(ctx, access); err != nil {
		s.logger.WarnContext(ctx, "fga sync: failed to publish update_access",
			"initiative_id", access.UID, "error", err)
	}
}

// syncFGADeleteTimeout bounds the flush syncFGADelete waits on. A missed
// delete can't be reconstructed by the reconcile job (it has no record of
// what no longer exists), so this blocks the caller briefly instead of
// detaching into a goroutine — a pod termination right after Delete returns
// would otherwise permanently strand the tuple withdrawal.
const syncFGADeleteTimeout = 5 * time.Second

// syncFGADelete publishes withdrawal of every publisher-managed tuple for a
// deleted initiative (lfx-crowdfunding#277). Blocks (bounded by
// syncFGADeleteTimeout) so Delete only returns after the flush completes or a
// broker-level failure is logged — see the timeout comment above for why.
func (s *InitiativeService) syncFGADelete(ctx context.Context, id string) {
	if s.fgaPublisher == nil {
		return
	}
	detached, cancel := context.WithTimeout(context.WithoutCancel(ctx), syncFGADeleteTimeout)
	defer cancel()
	if err := s.fgaPublisher.DeleteAccess(detached, id); err != nil {
		s.logger.WarnContext(detached, "fga sync: failed to publish delete_access",
			"initiative_id", id, "error", err)
	}
}

// enrichTransactionsFromDB batch-looks up users from the CF DB and merges
// name + avatar_url onto each transaction. Org rows carry their name from Ledger
// and the logo of the b2b_org their domain is matched to (#472), or of the
// legacy CF org whose id keys a domainless row (lfx-self-serve-ops#1647).
// Falls back to a deterministic generated avatar when no DB record is found.
// With maskAnonymous set, rows flagged Anonymous keep only their org (#466):
// the person, including the ledger's submitter name, shows as "Anonymous".
func enrichTransactionsFromDB(ctx context.Context, repo domain.InitiativeRepository, logoRepo orgLogoReader, txns []models.Transaction, maskAnonymous bool) {
	if len(txns) == 0 {
		return
	}
	// Collect unique IDs to look up.
	userIDs := make([]string, 0, len(txns))
	seenUsers := map[string]bool{}
	// Ledger keys an org by its domain, else its legacy CF org id.
	orgKeys := make([]string, 0, len(txns))
	for _, t := range txns {
		if showsOrg(t) {
			orgKeys = append(orgKeys, cmp.Or(t.LedgerOrgDomain, t.LedgerOrgID))
		}
		hide := maskAnonymous && t.Anonymous
		if !hide && t.LedgerUserID != "" && !seenUsers[t.LedgerUserID] {
			userIDs = append(userIDs, t.LedgerUserID)
			seenUsers[t.LedgerUserID] = true
		}
	}

	users, err := repo.GetUsersByLegacyIDs(ctx, userIDs)
	if err != nil {
		slog.WarnContext(ctx, "failed to look up donor users", "error", err)
		users = map[string]models.User{}
	}
	logos := orgLogos(ctx, logoRepo, orgKeys)
	for i := range txns {
		t := &txns[i]
		hide := maskAnonymous && t.Anonymous
		if hide {
			// DonorName starts as the ledger's submitter name: drop it so an
			// unmatched org or user can't fall back to the person's name.
			t.DonorName = ""
			t.DonorUsername = ""
		} else if maskAnonymous && models.LooksLikeEmail(t.DonorName) {
			// Public rows never show an email as the name (#513). Done before
			// branching so every path that keeps the Ledger submitter name, and
			// the avatar generated from it, is covered.
			t.DonorName = anonymousName
		}
		// A payout's org paid for it; the row shows its payee (#489), so it
		// takes the person path below.
		orgRow := showsOrg(*t)
		if orgRow && t.LedgerOrgName != "" {
			// The org as the donor stated it (#365); no CF row to look up.
			t.DonorName = t.LedgerOrgName
			t.DonorLogoURL = cmp.Or(logos[cmp.Or(t.LedgerOrgDomain, t.LedgerOrgID)], generatedAvatarURL(cmp.Or(t.LedgerOrgDomain, t.LedgerOrgName), t.DonorName))
		} else if orgRow && t.LedgerOrgID != "" {
			// An unnamed Ledger org row; the #408 backfill named every legacy one.
			if t.DonorName == "" {
				t.DonorName = anonymousName
			}
			if t.DonorLogoURL == "" {
				t.DonorLogoURL = cmp.Or(logos[t.LedgerOrgID], generatedAvatarURL(t.LedgerOrgID, t.DonorName))
			}
		} else if hide {
			t.DonorName = anonymousName
			t.DonorLogoURL = anonymousAvatarURL()
		} else if t.LedgerUserID != "" {
			if user, ok := users[t.LedgerUserID]; ok {
				name := user.Name
				if maskAnonymous {
					name = user.PublicName()
				}
				if name != "" {
					t.DonorName = name
				}
				t.DonorLogoURL = user.AvatarURL
			}
			if t.DonorName == "" {
				t.DonorName = anonymousName
			}
			if t.DonorLogoURL == "" {
				t.DonorLogoURL = generatedAvatarURL(t.LedgerUserID, t.DonorName)
			}
		}
	}
}

// showsOrg reports whether a transaction is shown as its org: every row with
// one except a reimbursement, whose org is whose money paid it (#489).
func showsOrg(t models.Transaction) bool {
	return t.Type != models.TransactionTypeReimbursement && (t.LedgerOrgName != "" || t.LedgerOrgID != "")
}

// avatarPalette is the set of background colors used for generated avatars.
// Chosen to be visually distinct and accessible against white text.
var avatarPalette = []string{"326CE5", "E6522C", "425CC7", "2E7D32", "6A1B9A", "00838F", "C62828", "558B2F"}

// generatedAvatarURL returns a deterministic UI Avatars URL for the given id and name.
// The background color is derived from a hash of id so the same entity always
// gets the same color across requests.
func generatedAvatarURL(id, name string) string {
	h := fnv.New32a()
	h.Write([]byte(id))
	color := avatarPalette[h.Sum32()%uint32(len(avatarPalette))]
	return fmt.Sprintf("https://ui-avatars.com/api/?name=%s&background=%s&color=fff&size=128&bold=true",
		url.QueryEscape(name), color)
}

// Delete removes an initiative, enforcing owner authorisation. Its recurring
// donations are cancelled first, as on hide and decline; if that fails the
// initiative is not deleted.
func (s *InitiativeService) Delete(ctx context.Context, id, callerUsername string) error {
	ctx, span := initiativeSvcTracer.Start(ctx, "InitiativeService.Delete")
	defer span.End()
	span.SetAttributes(attribute.String("initiative.id", id))

	existing, err := s.repo.GetByID(ctx, id)
	if err != nil {
		span.RecordError(err)
		return err
	}

	caller, err := s.userRepo.GetByUsername(ctx, callerUsername)
	if err != nil {
		if errors.Is(err, domain.ErrUserNotFound) {
			// Unknown caller cannot own any initiative.
			return domain.ErrForbidden
		}
		span.RecordError(err)
		return err
	}
	ok, err := canManage(ctx, s.roleResolver, caller, existing)
	if err != nil {
		span.RecordError(err)
		return err
	}
	if !ok {
		return domain.ErrInitiativeNotFound
	}
	// Cancel before the delete, as hide and decline do: a failure aborts the
	// delete so it can be retried (cancellation is idempotent).
	if err := s.cancelInitiativeSubscriptions(ctx, existing.ID); err != nil {
		span.RecordError(err)
		return err
	}
	if err := s.repo.Delete(ctx, id); err != nil {
		span.RecordError(err)
		return fmt.Errorf("delete initiative: %w", err)
	}
	s.syncFGADelete(ctx, id)
	return nil
}
