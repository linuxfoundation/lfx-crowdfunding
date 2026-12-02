// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package domain defines shared domain errors and repository contracts.
package domain

import (
	"context"

	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain/models"
)

// InitiativeRepository defines persistence operations for initiatives.
type InitiativeRepository interface {
	GetByID(ctx context.Context, id string) (*models.Initiative, error)
	GetBySlug(ctx context.Context, slug string) (*models.Initiative, error)
	// GetIDBySlug returns the UUID for a published initiative with the given slug.
	// Used by the transactions handler to resolve a public slug without triggering Ledger enrichment.
	GetIDBySlug(ctx context.Context, slug string) (string, error)
	// ResolveSlug returns the UUID for an initiative with the given slug, regardless of status.
	// Used by admin flows (e.g. approval processing) where the initiative may not yet be published.
	ResolveSlug(ctx context.Context, slug string) (string, error)
	List(ctx context.Context, filter models.InitiativeFilter) ([]*models.Initiative, *models.PaginationMeta, error)
	Create(ctx context.Context, initiative *models.Initiative, input models.InitiativeCreateInput) (*models.Initiative, error)
	Update(ctx context.Context, initiative *models.Initiative, input models.InitiativeUpdateInput) (*models.Initiative, error)
	Delete(ctx context.Context, id string) error
	// UpdateStripeProductID patches only the stripe_product_id column for the given
	// initiative. Used to auto-heal initiatives with stale/missing Stripe products.
	UpdateStripeProductID(ctx context.Context, id, productID string) error
	// UpdateAttribution patches only the attribution columns and updated_by,
	// and only while the initiative is submitted (ErrInvalidInput otherwise).
	UpdateAttribution(ctx context.Context, id string, a models.Attribution, updatedBy string) error

	// GetUsersByIDs returns a map of user UUID → User for the given UUIDs.
	// Missing IDs are absent from the map. Used to enrich Ledger transactions.
	GetUsersByIDs(ctx context.Context, userIDs []string) (map[string]models.User, error)

	// GetUsersByLegacyIDs returns a map of legacy_user_id → User for the given
	// Auth0 subjects. Missing IDs are absent from the map.
	// Used to enrich Ledger transactions where UserID is an Auth0 subject.
	GetUsersByLegacyIDs(ctx context.Context, legacyIDs []string) (map[string]models.User, error)

	// GetInitiativesByIDs returns a map of initiative UUID → Initiative for the given IDs.
	// IDs not found in the DB are silently omitted from the result.
	GetInitiativesByIDs(ctx context.Context, ids []string) (map[string]*models.Initiative, error)

	// GetOwnerInfoBySlug returns the email and display name of the owner of the
	// initiative with the given slug, regardless of initiative status. Used by M2M callers.
	GetOwnerInfoBySlug(ctx context.Context, slug string) (models.OwnerInfo, error)

	// ListBeneficiaryEmails returns the distinct, lower-cased, whitespace-trimmed email
	// addresses of the current beneficiaries of the initiative with the given UUID,
	// regardless of initiative status. Returns ErrInitiativeNotFound when no such
	// initiative exists. Used by M2M callers.
	ListBeneficiaryEmails(ctx context.Context, id string) ([]string, error)

	// ListPublished returns the ID and Name of every published initiative.
	// Intended for M2M callers only (e.g. Reimbursement Service).
	ListPublished(ctx context.Context) ([]models.InitiativeSummary, error)
}

// DonationRepository defines persistence operations for donations.
type DonationRepository interface {
	GetByID(ctx context.Context, id string) (*models.Donation, error)
	ListByInitiative(ctx context.Context, initiativeID string, filter models.DonationFilter) ([]models.Donation, *models.PaginationMeta, error)
	ListByUser(ctx context.Context, userID string, filter models.DonationFilter) ([]models.Donation, *models.PaginationMeta, error)
	Create(ctx context.Context, donation *models.Donation) (*models.Donation, error)
	// UpdateByPaymentIntentID is called by the Stripe webhook to reconcile async 3DS results.
	// It returns the donation's b2b_org SFID, or "" when none has been matched yet.
	UpdateByPaymentIntentID(ctx context.Context, piID, status, chargeID string) (string, error)
	// SetB2BOrgSFID stores the matched b2b_org SFID; an SFID already stored is kept.
	SetB2BOrgSFID(ctx context.Context, id, sfid string) error
	// ListOrgDonations returns all succeeded donations made by organisations,
	// enriched with org name, initiative name, and donor display name.
	// Used exclusively for the internal CSV export endpoint.
	ListOrgDonations(ctx context.Context) ([]models.OrgDonationRow, error)
	// ListByB2BOrg returns succeeded donations and paid subscriptions matched to
	// the b2b_org SFID, newest first.
	ListByB2BOrg(ctx context.Context, sfid string, limit, offset int) ([]models.OrgLensDonation, *models.PaginationMeta, error)
}

// OfflineDonationRepository stores offline org donations recorded by approvers
// (#464) in the donations table.
type OfflineDonationRepository interface {
	// CreateOffline inserts d as pending. When a donation with the same
	// SourceTxnID (ignoring case) already exists it returns that one and created=false.
	CreateOffline(ctx context.Context, d *models.OfflineDonation) (stored *models.OfflineDonation, created bool, err error)
	// LockOfflineReference serializes Record calls for one SourceTxnID (ignoring
	// case) across replicas until unlock is called.
	LockOfflineReference(ctx context.Context, sourceTxnID string) (unlock func(), err error)
	// SetOfflineB2BOrg fills the SFID of a pending offline donation that has none.
	SetOfflineB2BOrg(ctx context.Context, id, sfid string) error
	// MarkOfflineSucceeded flips a pending offline donation to succeeded once
	// the Ledger has it; it fails when no pending row with that id exists.
	MarkOfflineSucceeded(ctx context.Context, id string) error
	// DeleteOfflinePending removes a pending offline donation the Ledger
	// rejected, so its reference can be reused.
	DeleteOfflinePending(ctx context.Context, id string) error
	// ListOffline returns offline donations, newest received first; an empty
	// initiativeID lists all of them.
	ListOffline(ctx context.Context, initiativeID string, limit, offset int) ([]models.OfflineDonation, *models.PaginationMeta, error)
}

// LedgerAdjustmentRepository stores returns and payouts recorded by approvers
// (#489). A source_txn_id is unique across these and offline donations, since
// the Ledger keeps one row per sourceTxnID.
type LedgerAdjustmentRepository interface {
	// LockReference serializes recording one SourceTxnID (ignoring case), for
	// adjustments and offline donations alike, until unlock is called.
	LockReference(ctx context.Context, sourceTxnID string) (unlock func(), err error)
	// CreateAdjustment inserts a as pending. When an adjustment with the same
	// SourceTxnID (ignoring case) exists it returns that one and created=false;
	// when an offline donation has it, it returns ErrSourceTxnIDTaken.
	CreateAdjustment(ctx context.Context, a *models.LedgerAdjustment) (stored *models.LedgerAdjustment, created bool, err error)
	// SetAdjustmentB2BOrg fills the SFID of a pending adjustment that has none.
	SetAdjustmentB2BOrg(ctx context.Context, id, sfid string) error
	// MarkAdjustmentSucceeded flips a pending adjustment to succeeded; it fails
	// when no pending row with that id exists.
	MarkAdjustmentSucceeded(ctx context.Context, id string) error
	// DeleteAdjustmentPending removes a pending adjustment the Ledger dropped.
	DeleteAdjustmentPending(ctx context.Context, id string) error
	// ListAdjustments returns adjustments, newest first; an empty
	// initiativeID lists all of them.
	ListAdjustments(ctx context.Context, initiativeID string, limit, offset int) ([]models.LedgerAdjustment, *models.PaginationMeta, error)
}

// SubscriptionRepository defines persistence operations for subscriptions.
type SubscriptionRepository interface {
	GetByID(ctx context.Context, id string) (*models.Subscription, error)
	// GetByIDForUser returns a single subscription by ID that belongs to the given user,
	// enriched with initiative name and logo. Returns ErrSubscriptionNotFound when the
	// subscription does not exist or belongs to a different user.
	GetByIDForUser(ctx context.Context, id, userID string) (*models.Subscription, error)
	// GetActiveByUserAndInitiative returns any subscription for the given user+initiative
	// that is not in a terminal state (i.e. status is active, incomplete, or past_due).
	// Returns ErrSubscriptionNotFound when no such subscription exists.
	GetActiveByUserAndInitiative(ctx context.Context, userID, initiativeID string) (*models.Subscription, error)
	ListByInitiative(ctx context.Context, initiativeID string, filter models.SubscriptionFilter) ([]models.Subscription, *models.PaginationMeta, error)
	ListByUser(ctx context.Context, userID string, filter models.SubscriptionFilter) ([]models.Subscription, *models.PaginationMeta, error)
	Create(ctx context.Context, sub *models.Subscription) (*models.Subscription, error)
	Update(ctx context.Context, sub *models.Subscription) (*models.Subscription, error)
	// UpdateByStripeSubscriptionID is called by the Stripe webhook to advance subscription status.
	// Canceled is terminal: moving a canceled row to another status returns ErrSubscriptionCanceled.
	UpdateByStripeSubscriptionID(ctx context.Context, stripeSubID, status string) error
	// SetB2BOrgSFID stores the matched b2b_org SFID; an SFID already stored is kept.
	SetB2BOrgSFID(ctx context.Context, id, sfid string) error
}

// DonorPrivacyRepository answers which donations hide the donor's identity and
// stores that choice (#466). Ledger rows are matched back to CF records by
// their Stripe IDs; ledger user IDs are users.legacy_user_id.
type DonorPrivacyRepository interface {
	// MatchLedgerRefs maps Stripe charge or PaymentIntent IDs to CF donations and
	// Stripe subscription IDs to CF subscriptions. Unmatched IDs are absent.
	MatchLedgerRefs(ctx context.Context, sourceTxnIDs, stripeSubscriptionIDs []string) (*models.LedgerRefMatches, error)
	// AnonymousDonors returns, per initiative ID, the ledger user IDs of donors
	// with any anonymous donation or subscription to that initiative.
	AnonymousDonors(ctx context.Context, initiativeIDs []string) (map[string]map[string]bool, error)
	// AnonymousLedgerUsers returns which of the given ledger user IDs have any
	// anonymous donation or subscription, on any initiative.
	AnonymousLedgerUsers(ctx context.Context, ledgerUserIDs []string) (map[string]bool, error)
	// IsPaymentIntentAnonymous reports whether the donation for a PaymentIntent is anonymous.
	IsPaymentIntentAnonymous(ctx context.Context, paymentIntentID string) (bool, error)
	// IsStripeSubscriptionAnonymous reports whether the subscription for a Stripe subscription ID is anonymous.
	IsStripeSubscriptionAnonymous(ctx context.Context, stripeSubscriptionID string) (bool, error)
	// SetDonationAnonymous updates a donation owned by userID (users.id).
	// Returns ErrDonationNotFound when the donation is missing or someone else's.
	SetDonationAnonymous(ctx context.Context, id, userID string, anonymous bool) error
	// SetSubscriptionAnonymous updates a subscription owned by userID (users.id).
	// Returns ErrSubscriptionNotFound when the subscription is missing or someone else's.
	SetSubscriptionAnonymous(ctx context.Context, id, userID string, anonymous bool) error
}

// OrgLogoRepository holds the logos of the b2b_orgs matched to org donations
// (#472), copied from member-service so donor lists never call it.
type OrgLogoRepository interface {
	// SetOrgLogo stores the logo of the b2b_org sfid; an empty logoURL removes it.
	SetOrgLogo(ctx context.Context, sfid, logoURL string) error
	// LogosByDomains maps org domains (Ledger's org key) to the logo of the
	// b2b_org their donations and subscriptions are matched to. A domain whose
	// rows carry more than one SFID, or whose org has no logo, is absent.
	LogosByDomains(ctx context.Context, domains []string) (map[string]string, error)
	// LogosByOrgKeys maps Ledger org keys to logos: a domain key as in
	// LogosByDomains, falling back to a legacy org mapped to that domain; a
	// legacy CF org UUID key to the logo uploaded to that org
	// (lfx-self-serve-ops#1647). Keys without a logo are absent.
	LogosByOrgKeys(ctx context.Context, keys []string) (map[string]string, error)
	// MatchedSFIDs returns every b2b_org SFID on a donation or subscription.
	MatchedSFIDs(ctx context.Context) ([]string, error)
}

// UserRepository defines persistence operations for users.
type UserRepository interface {
	// GetByUsername retrieves a user by their LF SSO username.
	GetByUsername(ctx context.Context, username string) (*models.User, error)
	// GetByID retrieves a user by their UUID primary key.
	GetByID(ctx context.Context, id string) (*models.User, error)
	Upsert(ctx context.Context, user *models.User) (*models.User, error)
	// UpdateStripeInfo persists the Stripe Customer ID and default PaymentMethod
	// after the user completes the setup-intent / attach-payment-method flow.
	// userUUID is the users.id UUID primary key.
	// An empty string for either field leaves the existing DB value unchanged.
	UpdateStripeInfo(ctx context.Context, userUUID, customerID, paymentMethodID string) error
	// ClearStripePaymentMethod sets stripe_default_payment_method to NULL.
	// userUUID is the users.id UUID primary key.
	// Called when the user removes their saved card.
	ClearStripePaymentMethod(ctx context.Context, userUUID string) error
}

// StatisticsRepository defines persistence operations for platform-wide statistics.
type StatisticsRepository interface {
	GetPlatformStatistics(ctx context.Context) (*models.PlatformStatistics, error)

	// GetUsersByIDs returns a map of user UUID → User for the given UUIDs.
	// Missing IDs are absent from the map. Used to enrich Ledger sponsor/donor data.
	GetUsersByIDs(ctx context.Context, userIDs []string) (map[string]models.User, error)

	// GetUsersByLegacyIDs returns a map of legacy_user_id → User for the given
	// Auth0 subjects. Missing IDs are absent from the map.
	// Used to enrich Ledger top-individuals and recent-donation data where the
	// user identifier is an Auth0 subject, not an internal UUID.
	GetUsersByLegacyIDs(ctx context.Context, legacyIDs []string) (map[string]models.User, error)

	// GetInitiativeNamesByIDs returns a map of initiative UUID → name for the given IDs.
	// Missing IDs are absent from the map. Used to enrich recent donation entries.
	GetInitiativeNamesByIDs(ctx context.Context, ids []string) (map[string]string, error)
}

// LedgerStatsRepository defines the persistence operations used exclusively by
// the ledger-stats-sync CronJob.  All methods are scoped to the batch read/write
// pattern of that job and should not be used by the HTTP API.
type LedgerStatsRepository interface {
	// ListActiveSyncIDs returns the UUIDs of all initiatives whose status is
	// not 'archived' or 'draft'.  These are the initiatives the CronJob must
	// attempt to sync on every run.
	ListActiveSyncIDs(ctx context.Context) ([]string, error)

	// BulkUpsertLedgerStats inserts or updates rows in initiative_ledger_stats.
	// Returns the number of rows successfully upserted.
	BulkUpsertLedgerStats(ctx context.Context, stats []models.LedgerStats) (int, error)

	// GetUsersByIDs returns a map of user UUID → User for all
	// IDs in the slice.  Missing IDs are simply absent from the map.
	GetUsersByIDs(ctx context.Context, userIDs []string) (map[string]models.User, error)
}

// MentorshipRepository defines persistence operations used by mentorship-sync.
// All methods are scoped to the batch upsert pattern of that CronJob.
type MentorshipRepository interface {
	// UpsertProgram creates or updates the initiative row for a mentorship program,
	// ensures the fixed mentee funding goal exists, and replaces beneficiaries,
	// skills, and mentors — all in a single transaction.
	// nil slice fields are skipped; non-nil (including empty) replace the existing rows.
	// The upsert key is the program's UUID (initiatives.id). Returns the initiative UUID.
	UpsertProgram(ctx context.Context, p models.MentorshipProgram) (string, error)

	// ListKnownProgramIDs returns every initiative id and jobspring_project_id in CF,
	// of any type or status. Used so backfill never touches a row that already exists.
	ListKnownProgramIDs(ctx context.Context) ([]string, error)
}

// AnnouncementRepository defines persistence operations for initiative announcements.
type AnnouncementRepository interface {
	// List returns paginated announcements for the given initiative,
	// ordered by created_on descending (newest first).
	List(ctx context.Context, initiativeID string, filter models.AnnouncementFilter) ([]models.Announcement, *models.PaginationMeta, error)

	// Create inserts a new announcement and returns the persisted record.
	Create(ctx context.Context, a *models.Announcement) (*models.Announcement, error)

	// Update patches the title and description of an announcement identified by
	// id and initiativeID. Returns ErrAnnouncementNotFound when no matching row exists.
	Update(ctx context.Context, id, initiativeID, updatedBy string, input models.AnnouncementUpdateInput) (*models.Announcement, error)

	// Delete removes an announcement by id scoped to initiativeID.
	// Returns ErrAnnouncementNotFound when no matching row exists.
	Delete(ctx context.Context, id, initiativeID string) error
}
