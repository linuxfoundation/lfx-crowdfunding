// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package db provides PostgreSQL connection helpers and repositories.
package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain/models"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/infrastructure/fga"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
)

var initiativeTracer = otel.Tracer("initiatives-db")

// InitiativeRepository implements domain.InitiativeRepository against PostgreSQL.
type InitiativeRepository struct {
	pool *pgxpool.Pool
}

// NewInitiativeRepository creates a new InitiativeRepository.
func NewInitiativeRepository(pool *pgxpool.Pool) *InitiativeRepository {
	return &InitiativeRepository{pool: pool}
}

// initiativeSelect is the common SELECT + JOIN used by both GetByID and List.
// It joins initiative_ledger_stats for financial data and uses a subquery for
// goals_total_cents to avoid row multiplication from a direct goals JOIN.
const initiativeSelect = `
	SELECT
		i.id, i.initiative_type, i.source_dynamo_table, i.owner_id,
		i.name, i.slug, i.status, i.industry, i.description, i.color,
		i.logo_url, i.website_url, i.coc_url,
		i.stripe_plan_id, i.stripe_product_id,
		i.accept_funding,
		i.cii_project_id, i.jobspring_project_id, i.stacks_identifier,
		i.eventbrite_url, i.application_url, i.event_start_date, i.event_end_date,
		i.country, i.city, i.is_online,
		i.donation_mode,
		i.attributed_to_type, i.attributed_to_uid, i.benefit_project_uid,
		i.attributed_to_name, i.attributed_to_logo_url,
		i.created_on, i.updated_on,
		COALESCE(ls.total_raised_cents, 0)      AS total_raised_cents,
		COALESCE(ls.total_debited_cents, 0)     AS total_disbursed_cents,
		COALESCE(ls.available_balance_cents, 0) AS available_balance_cents,
		COALESCE(ls.supporters, 0)              AS supporters,
		COALESCE((
			SELECT SUM(amount_in_cents)::bigint
			FROM initiative_goals
			WHERE initiative_id = i.id
		), 0)::bigint AS goals_total_cents,
		COALESCE(ls.sponsors, '{}')::jsonb      AS sponsors
	FROM initiatives i
	LEFT JOIN initiative_ledger_stats ls ON ls.initiative_id = i.id`

// GetByID retrieves a single initiative by its UUID primary key.
func (r *InitiativeRepository) GetByID(ctx context.Context, id string) (*models.Initiative, error) {
	ctx, span := initiativeTracer.Start(ctx, "db.initiatives.GetByID")
	defer span.End()
	span.SetAttributes(attribute.String("db.initiative_id", id))

	q := initiativeSelect + " WHERE i.id = $1"
	row := r.pool.QueryRow(ctx, q, id)
	initiative, err := scanInitiative(row)
	if err != nil {
		if !errors.Is(err, domain.ErrInitiativeNotFound) {
			span.RecordError(err)
		}
		return nil, err
	}

	if err := r.enrichDetail(ctx, initiative); err != nil {
		span.RecordError(err)
		return nil, err
	}
	return initiative, nil
}

// GetBySlug retrieves a single initiative by its URL slug.
func (r *InitiativeRepository) GetBySlug(ctx context.Context, slug string) (*models.Initiative, error) {
	ctx, span := initiativeTracer.Start(ctx, "db.initiatives.GetBySlug")
	defer span.End()
	span.SetAttributes(attribute.String("db.initiative_slug", slug))

	q := initiativeSelect + " WHERE i.slug = $1"
	row := r.pool.QueryRow(ctx, q, slug)
	initiative, err := scanInitiative(row)
	if err != nil {
		if !errors.Is(err, domain.ErrInitiativeNotFound) {
			span.RecordError(err)
		}
		return nil, err
	}

	if err := r.enrichDetail(ctx, initiative); err != nil {
		span.RecordError(err)
		return nil, err
	}
	return initiative, nil
}

// GetIDBySlug returns the UUID of the initiative with the given slug.
// Cheaper than GetBySlug — no goals query, no Ledger enrichment.
// Only matches published initiatives; use ResolveSlug for admin flows.
func (r *InitiativeRepository) GetIDBySlug(ctx context.Context, slug string) (string, error) {
	ctx, span := initiativeTracer.Start(ctx, "db.initiatives.GetIDBySlug")
	defer span.End()
	span.SetAttributes(attribute.String("db.initiative_slug", slug))

	var id string
	err := r.pool.QueryRow(ctx, `SELECT id FROM initiatives WHERE slug = $1 AND LOWER(status) = $2`, slug, models.StatusPublished).Scan(&id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", domain.ErrInitiativeNotFound
		}
		span.RecordError(err)
		return "", fmt.Errorf("get id by slug: %w", err)
	}
	return id, nil
}

// ResolveSlug returns the UUID of the initiative with the given slug, regardless of status.
// Used by admin flows (e.g. approval) where the initiative is not yet published.
func (r *InitiativeRepository) ResolveSlug(ctx context.Context, slug string) (string, error) {
	ctx, span := initiativeTracer.Start(ctx, "db.initiatives.ResolveSlug")
	defer span.End()
	span.SetAttributes(attribute.String("db.initiative_slug", slug))

	var id string
	err := r.pool.QueryRow(ctx, `SELECT id FROM initiatives WHERE slug = $1`, slug).Scan(&id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", domain.ErrInitiativeNotFound
		}
		span.RecordError(err)
		return "", fmt.Errorf("resolve slug: %w", err)
	}
	return id, nil
}

// GetOwnerInfoBySlug returns the email and display name of the initiative owner in a
// single JOIN query. It matches any initiative status, making it suitable for M2M callers.
func (r *InitiativeRepository) GetOwnerInfoBySlug(ctx context.Context, slug string) (models.OwnerInfo, error) {
	ctx, span := initiativeTracer.Start(ctx, "db.initiatives.GetOwnerInfoBySlug")
	defer span.End()
	span.SetAttributes(attribute.String("db.initiative_slug", slug))

	var email, name *string
	err := r.pool.QueryRow(ctx, `
		SELECT u.email, u.name
		FROM initiatives i
		JOIN users u ON u.id = i.owner_id
		WHERE i.slug = $1`, slug).Scan(&email, &name)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return models.OwnerInfo{}, domain.ErrInitiativeNotFound
		}
		span.RecordError(err)
		return models.OwnerInfo{}, fmt.Errorf("get owner info by slug: %w", err)
	}
	if email == nil {
		return models.OwnerInfo{}, domain.ErrProfileNotSynced
	}
	info := models.OwnerInfo{Email: *email}
	if name != nil {
		info.Name = *name
	}
	return info, nil
}

// ListBeneficiaryEmails returns the distinct, lower-cased, sorted emails of the initiative's
// current beneficiaries. The LEFT JOIN yields a single NULL row for an initiative without
// beneficiaries, so zero rows means the initiative itself does not exist.
func (r *InitiativeRepository) ListBeneficiaryEmails(ctx context.Context, id string) ([]string, error) {
	ctx, span := initiativeTracer.Start(ctx, "db.initiatives.ListBeneficiaryEmails")
	defer span.End()
	span.SetAttributes(attribute.String("db.initiative_id", id))

	rows, err := r.pool.Query(ctx, `
		SELECT b.email
		FROM initiatives i
		LEFT JOIN initiative_beneficiaries b ON b.initiative_id = i.id
		WHERE i.id = $1`, id)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("list beneficiary emails: %w", err)
	}
	defer rows.Close()

	found := false
	seen := map[string]struct{}{}
	emails := []string{}
	for rows.Next() {
		found = true
		var raw *string
		if err := rows.Scan(&raw); err != nil {
			span.RecordError(err)
			return nil, fmt.Errorf("scan beneficiary email: %w", err)
		}
		if raw == nil {
			continue
		}
		// Normalized here rather than in SQL: TRIM strips only spaces, and stored
		// emails can carry tabs, line breaks or non-breaking spaces.
		email := strings.ToLower(strings.TrimSpace(*raw))
		if email == "" {
			continue
		}
		if _, dup := seen[email]; dup {
			continue
		}
		seen[email] = struct{}{}
		emails = append(emails, email)
	}
	if err := rows.Err(); err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("iterate beneficiary emails: %w", err)
	}
	if !found {
		return nil, domain.ErrInitiativeNotFound
	}
	slices.Sort(emails)
	return emails, nil
}

// ListPublished returns the ID and Name of every published initiative, ordered by name.
// Intended for M2M callers — no pagination, no Ledger enrichment.
func (r *InitiativeRepository) ListPublished(ctx context.Context) ([]models.InitiativeSummary, error) {
	ctx, span := initiativeTracer.Start(ctx, "db.initiatives.ListPublished")
	defer span.End()

	rows, err := r.pool.Query(ctx, `
		SELECT id, name
		FROM initiatives
		WHERE LOWER(status) = $1
		ORDER BY name`, models.StatusPublished)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("list published initiatives: %w", err)
	}
	defer rows.Close()

	var results []models.InitiativeSummary
	for rows.Next() {
		var s models.InitiativeSummary
		if err := rows.Scan(&s.ID, &s.Name); err != nil {
			span.RecordError(err)
			return nil, fmt.Errorf("scan published initiative: %w", err)
		}
		results = append(results, s)
	}
	if err := rows.Err(); err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("iterate published initiatives: %w", err)
	}
	return results, nil
}

// ListForFGABackfill returns the current owner/attribution/published state of
// every initiative, for the one-time FGA tuple backfill (lfx-crowdfunding#277).
// Unpaginated and skips Ledger enrichment — the backfill only needs what
// fga.Publisher.UpdateAccess consumes. owner_id is a NOT NULL FK to users, so
// the join never drops a row.
func (r *InitiativeRepository) ListForFGABackfill(ctx context.Context) ([]fga.InitiativeAccess, error) {
	ctx, span := initiativeTracer.Start(ctx, "db.initiatives.ListForFGABackfill")
	defer span.End()

	rows, err := r.pool.Query(ctx, `
		SELECT i.id, u.username, i.attributed_to_type, i.attributed_to_uid, i.status
		FROM initiatives i
		JOIN users u ON u.id = i.owner_id`)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("list initiatives for fga backfill: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	var results []fga.InitiativeAccess
	for rows.Next() {
		var access fga.InitiativeAccess
		var attrType, attrUID *string
		var status models.InitiativeStatus
		if err := rows.Scan(&access.UID, &access.OwnerUsername, &attrType, &attrUID, &status); err != nil {
			span.RecordError(err)
			return nil, fmt.Errorf("scan fga backfill row: %w", err)
		}
		if attrType != nil {
			access.Attribution.Type = models.AttributionType(*attrType)
		}
		if attrUID != nil {
			access.Attribution.EntityUID = *attrUID
		}
		access.Attribution = access.Attribution.Canonical()
		access.Published = strings.EqualFold(string(status), string(models.StatusPublished))
		results = append(results, access)
	}
	if err := rows.Err(); err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("iterate fga backfill rows: %w", err)
	}
	return results, nil
}

// List retrieves initiatives matching the filter with pagination.
func (r *InitiativeRepository) List(ctx context.Context, filter models.InitiativeFilter) ([]*models.Initiative, *models.PaginationMeta, error) {
	ctx, span := initiativeTracer.Start(ctx, "db.initiatives.List")
	defer span.End()

	limit := filter.Limit
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}

	args := []any{}
	argN := 1
	where := "WHERE 1=1"

	if filter.OwnerID != "" {
		where += fmt.Sprintf(" AND i.owner_id = $%d", argN)
		args = append(args, filter.OwnerID)
		argN++
	}
	if filter.AttributedToUID != "" {
		where += fmt.Sprintf(" AND i.attributed_to_type = $%d AND i.attributed_to_uid = $%d", argN, argN+1)
		args = append(args, string(filter.AttributedToType), filter.AttributedToUID)
		argN += 2
	}
	if filter.InitiativeType != "" {
		where += fmt.Sprintf(" AND i.initiative_type = $%d", argN)
		args = append(args, filter.InitiativeType)
		argN++
	}
	switch {
	case len(filter.Statuses) > 0:
		placeholders := make([]string, len(filter.Statuses))
		for i, s := range filter.Statuses {
			placeholders[i] = fmt.Sprintf("$%d", argN)
			args = append(args, strings.ToLower(string(s)))
			argN++
		}
		where += " AND LOWER(i.status) IN (" + strings.Join(placeholders, ", ") + ")"
	case filter.Status != "":
		where += fmt.Sprintf(" AND LOWER(i.status) = $%d", argN)
		args = append(args, strings.ToLower(string(filter.Status)))
		argN++
	}
	if filter.Search != "" {
		where += fmt.Sprintf(" AND (i.name ILIKE $%d OR i.description ILIKE $%d)", argN, argN)
		args = append(args, "%"+filter.Search+"%")
		argN++
	}

	// Count — no JOIN needed
	countQuery := "SELECT COUNT(*) FROM initiatives i " + where
	var total int
	if err := r.pool.QueryRow(ctx, countQuery, args...).Scan(&total); err != nil {
		span.RecordError(err)
		return nil, nil, fmt.Errorf("count initiatives: %w", err)
	}

	// Sort — allowlist prevents SQL injection
	orderCol := "i.created_on"
	switch filter.SortBy {
	case "supporters":
		orderCol = "COALESCE(ls.supporters, 0)"
	case "total_raised":
		orderCol = "COALESCE(ls.total_raised_cents, 0)"
	case "name":
		orderCol = "LOWER(i.name)"
	case "trending":
		// "Trending" = number of supports (donations + subscriptions) started
		// in the last 30 days, per LFXV2-2533. Uses the local donations/
		// subscriptions tables (v2-era only) rather than the all-time Ledger-
		// synced supporters count.
		orderCol = `((SELECT COUNT(*) FROM donations d
				WHERE d.initiative_id = i.id AND d.status = 'succeeded'
					AND d.created_on >= NOW() - INTERVAL '30 days')
			+ (SELECT COUNT(*) FROM subscriptions s
				WHERE s.initiative_id = i.id AND s.status = 'active'
					AND s.created_on >= NOW() - INTERVAL '30 days'))`
	}
	orderDir := "DESC"
	if filter.SortDir == "asc" {
		orderDir = "ASC"
	}

	args = append(args, limit, offset)
	// When sorting by a financial metric, append created_on+id as tiebreakers for
	// deterministic pagination. When using the default created_on sort, i.id alone
	// is sufficient to break ties (avoids repeating the same column).
	secondarySort := ", i.created_on DESC, i.id"
	switch filter.SortBy {
	case "", "created_on":
		secondarySort = ", i.id"
	case "trending":
		// Quiet periods (few/no supports in the window) fall back to all-time
		// popularity instead of pure recency, so the trending section doesn't
		// look empty or arbitrary between bursts of activity.
		secondarySort = ", COALESCE(ls.supporters, 0) DESC, i.created_on DESC, i.id"
	}
	dataQuery := fmt.Sprintf("%s %s ORDER BY %s %s%s LIMIT $%d OFFSET $%d",
		initiativeSelect, where, orderCol, orderDir, secondarySort, argN, argN+1)

	rows, err := r.pool.Query(ctx, dataQuery, args...)
	if err != nil {
		span.RecordError(err)
		return nil, nil, fmt.Errorf("list initiatives: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	var initiatives []*models.Initiative
	var ids []string
	for rows.Next() {
		i, err := scanInitiative(rows)
		if err != nil {
			span.RecordError(err)
			return nil, nil, fmt.Errorf("scan initiative: %w", err)
		}
		initiatives = append(initiatives, i)
		ids = append(ids, i.ID)
	}
	if err := rows.Err(); err != nil {
		span.RecordError(err)
		return nil, nil, fmt.Errorf("iterate initiatives: %w", err)
	}

	// Fetch all goals for the returned initiatives in one query
	if len(ids) > 0 {
		goalsByID, err := r.listGoalsForIDs(ctx, ids)
		if err != nil {
			span.RecordError(err)
			return nil, nil, err
		}
		for _, i := range initiatives {
			if goals, ok := goalsByID[i.ID]; ok {
				i.Goals = goals
			}
		}
	}

	meta := &models.PaginationMeta{Total: total, Limit: limit, Offset: offset}
	return initiatives, meta, nil
}

// SQL constants for Create — grouped here so they can be read together and
// linted independently of the surrounding logic.
const (
	insertInitiative = `
		INSERT INTO initiatives
		       (id, initiative_type, owner_id, name, slug, status, industry,
		        description, color, logo_url, website_url, coc_url,
		        stripe_plan_id, stripe_product_id, accept_funding, cii_project_id,
		        eventbrite_url, application_url, event_start_date, event_end_date,
		        country, city, is_online, donation_mode,
		        attributed_to_type, attributed_to_uid, benefit_project_uid,
		        attributed_to_name, attributed_to_logo_url)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,
		        $16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29)`

	insertGoal = `
		INSERT INTO initiative_goals
		       (id, initiative_id, name, amount_in_cents, allocation,
		        repo_link, description, color, icon, sort_order)
		VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, $6, $7, $8, $9)`

	insertBeneficiary = `
		INSERT INTO initiative_beneficiaries (id, initiative_id, name, email)
		VALUES (gen_random_uuid(), $1, $2, $3)`

	insertCustomWebsite = `
		INSERT INTO initiative_custom_websites (id, initiative_id, name, url)
		VALUES (gen_random_uuid(), $1, $2, $3)`

	insertContributor = `
		INSERT INTO initiative_contributors (id, initiative_id, name, email)
		VALUES (gen_random_uuid(), $1, $2, $3)`

	insertMentor = `
		INSERT INTO initiative_mentors
		       (id, initiative_id, name, email, avatar_url, introduction)
		VALUES (gen_random_uuid(), $1, $2, $3, $4, $5)`

	insertProgramTerm = `
		INSERT INTO initiative_program_info_terms
		       (id, initiative_id, term, sort_order)
		VALUES (gen_random_uuid(), $1, $2, $3)`

	insertProgramSkill = `
		INSERT INTO initiative_program_info_skills (id, initiative_id, skill)
		VALUES (gen_random_uuid(), $1, $2)
		ON CONFLICT (initiative_id, skill) DO NOTHING`

	insertProgramConfig = `
		INSERT INTO initiative_program_info_config (initiative_id, terms_conditions)
		VALUES ($1, $2)`

	insertProgramCustomTerm = `
		INSERT INTO initiative_program_info_custom_term
		       (initiative_id, term_name, start_month, end_month, year)
		VALUES ($1, $2, $3, $4, $5)`

	insertSponsorshipTier = `
		INSERT INTO initiative_sponsorship_tiers
		       (id, initiative_id, name, description, color, icon, minimum, sort_order, enabled, benefits)
		VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, $6, $7, $8, $9)`

	insertOSTIFDetail = `
		INSERT INTO initiative_ostif_detail
		       (initiative_id, monetization_strategy, current_security_strategy,
		        license_type, total_budget_in_cents, terms_conditions)
		VALUES ($1, $2, $3, $4, $5, $6)`

	insertContact = `
		INSERT INTO initiative_contacts
		       (id, initiative_id, contact_type, first_name, last_name, email,
		        phone_number, other_contact_option, preferred_contact_method)
		VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, $6, $7, $8)`

	insertGitHubStats = `
		INSERT INTO initiative_github_stats (initiative_id, forks, stars, open_issues)
		VALUES ($1, 0, 0, 0)`

	insertEntityDetails = `
		INSERT INTO initiative_entity_details (initiative_id, details)
		VALUES ($1, $2)`

	// DELETE constants used by the transactional Update to replace child rows.
	deleteGoals             = `DELETE FROM initiative_goals WHERE initiative_id = $1`
	deleteBeneficiaries     = `DELETE FROM initiative_beneficiaries WHERE initiative_id = $1`
	deleteCustomWebsites    = `DELETE FROM initiative_custom_websites WHERE initiative_id = $1`
	deleteContributors      = `DELETE FROM initiative_contributors WHERE initiative_id = $1`
	deleteMentors           = `DELETE FROM initiative_mentors WHERE initiative_id = $1`
	deleteProgramTerms      = `DELETE FROM initiative_program_info_terms WHERE initiative_id = $1`
	deleteProgramSkills     = `DELETE FROM initiative_program_info_skills WHERE initiative_id = $1`
	deleteProgramConfig     = `DELETE FROM initiative_program_info_config WHERE initiative_id = $1`
	deleteProgramCustomTerm = `DELETE FROM initiative_program_info_custom_term WHERE initiative_id = $1`
	deleteSponsorshipTiers  = `DELETE FROM initiative_sponsorship_tiers WHERE initiative_id = $1`
	deleteOSTIFDetail       = `DELETE FROM initiative_ostif_detail WHERE initiative_id = $1`
	deleteContacts          = `DELETE FROM initiative_contacts WHERE initiative_id = $1`
	deleteEntityDetails     = `DELETE FROM initiative_entity_details WHERE initiative_id = $1`

	updateInitiative = `
		UPDATE initiatives SET
		    name              = $2,
		    slug              = $3,
		    status            = $4,
		    industry          = $5,
		    description       = $6,
		    color             = $7,
		    logo_url          = $8,
		    website_url       = $9,
		    coc_url           = $10,
		    accept_funding    = $11,
		    cii_project_id    = $12,
		    eventbrite_url    = $13,
		    application_url   = $14,
		    event_start_date  = $15,
		    event_end_date    = $16,
		    country           = $17,
		    city              = $18,
		    is_online         = $19,
		    donation_mode     = $20,
		    attributed_to_type   = $21,
		    attributed_to_uid    = $22,
		    benefit_project_uid  = $23,
		    updated_by           = COALESCE($24, updated_by), -- keep last editor when caller supplies none (e.g. ProcessApproval)
		    attributed_to_name     = $25,
		    attributed_to_logo_url = $26
		WHERE id = $1`
)

// slugConflict maps a unique violation on idx_initiatives_slug to
// domain.ErrConflict so a taken slug returns 409 instead of 500.
func slugConflict(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "idx_initiatives_slug" {
		return fmt.Errorf("%w: slug is already in use", domain.ErrConflict)
	}
	return err
}

// Create inserts a new initiative and all of its child-table rows in a single
// transaction. If any insert fails the transaction is rolled back and the error
// is returned. On success it re-fetches the row via GetByID so that all
// computed columns (e.g. ledger stats) are correctly zero-initialised.
func (r *InitiativeRepository) Create(ctx context.Context, i *models.Initiative, input models.InitiativeCreateInput) (_ *models.Initiative, retErr error) {
	ctx, span := initiativeTracer.Start(ctx, "db.initiatives.Create")
	defer func() {
		if retErr != nil {
			span.RecordError(retErr)
		}
		span.End()
	}()
	span.SetAttributes(attribute.String("db.initiative_id", i.ID))

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	// 1. Main initiatives row — optional string fields use nullableString(); is_online is always written.
	if _, err = tx.Exec(ctx, insertInitiative,
		i.ID, i.InitiativeType, i.OwnerID, i.Name, nullableString(i.Slug), nullableString(string(i.Status)),
		nullableString(i.Industry), nullableString(i.Description), nullableString(i.Color),
		nullableString(i.LogoURL), nullableString(i.WebsiteURL), nullableString(i.CocURL),
		nullableString(i.StripePlanID), nullableString(i.StripeProductID),
		i.AcceptFunding, nullableString(i.CiiProjectID),
		nullableString(i.EventbriteURL), nullableString(i.ApplicationURL),
		i.EventStartDate, i.EventEndDate,
		nullableString(i.Country), nullableString(i.City), i.IsOnline,
		string(i.DonationMode),
		attributionType(i.Attribution), nullableString(i.Attribution.EntityUID), nullableString(i.BenefitProjectUID),
		nullableString(i.Attribution.Name), nullableString(i.Attribution.LogoURL),
	); err != nil {
		return nil, fmt.Errorf("create initiative: %w", slugConflict(err))
	}

	// 2. Goals
	for _, g := range input.Goals {
		if _, err = tx.Exec(ctx, insertGoal,
			i.ID, g.Name, g.AmountInCents,
			nullableString(g.Allocation), nullableString(g.RepoLink), nullableString(g.Description),
			nullableString(g.Color), nullableString(g.Icon), g.SortOrder,
		); err != nil {
			return nil, fmt.Errorf("insert goal %q: %w", g.Name, err)
		}
	}

	// 3. Beneficiaries
	for _, b := range input.Beneficiaries {
		if _, err = tx.Exec(ctx, insertBeneficiary,
			i.ID, nullableString(b.Name), nullableString(b.Email),
		); err != nil {
			return nil, fmt.Errorf("insert beneficiary %q: %w", b.Email, err)
		}
	}

	// 4. Custom websites
	for _, w := range input.CustomWebsites {
		if _, err = tx.Exec(ctx, insertCustomWebsite,
			i.ID, nullableString(w.Name), w.URL,
		); err != nil {
			return nil, fmt.Errorf("insert custom website %q: %w", w.URL, err)
		}
	}

	// 5. Contributors (project only)
	for _, c := range input.Contributors {
		if _, err = tx.Exec(ctx, insertContributor,
			i.ID, nullableString(c.Name), nullableString(c.Email),
		); err != nil {
			return nil, fmt.Errorf("insert contributor %q: %w", c.Email, err)
		}
	}

	// 6. Mentors (mentorship only)
	for _, m := range input.Mentors {
		if _, err = tx.Exec(ctx, insertMentor,
			i.ID, nullableString(m.Name), nullableString(m.Email),
			nullableString(m.AvatarURL), nullableString(m.Introduction),
		); err != nil {
			return nil, fmt.Errorf("insert mentor %q: %w", m.Email, err)
		}
	}

	// 7. Program info (mentorship only)
	if input.ProgramInfo != nil {
		for idx, term := range input.ProgramInfo.Terms {
			if _, err = tx.Exec(ctx, insertProgramTerm,
				i.ID, term, idx,
			); err != nil {
				return nil, fmt.Errorf("insert program term %q: %w", term, err)
			}
		}

		for _, skill := range input.ProgramInfo.Skills {
			if _, err = tx.Exec(ctx, insertProgramSkill,
				i.ID, skill,
			); err != nil {
				return nil, fmt.Errorf("insert program skill %q: %w", skill, err)
			}
		}

		if _, err = tx.Exec(ctx, insertProgramConfig,
			i.ID, input.ProgramInfo.TermsConditions,
		); err != nil {
			return nil, fmt.Errorf("insert program config: %w", err)
		}

		if ct := input.ProgramInfo.CustomTerm; ct != nil && ct.TermName != "" {
			if _, err = tx.Exec(ctx, insertProgramCustomTerm,
				i.ID, ct.TermName,
				nullableString(ct.StartMonth), nullableString(ct.EndMonth),
				ct.Year,
			); err != nil {
				return nil, fmt.Errorf("insert program custom term: %w", err)
			}
		}
	}

	// 8. Sponsorship tiers (entity only)
	for _, t := range input.SponsorshipTiers {
		if _, err = tx.Exec(ctx, insertSponsorshipTier,
			i.ID, nullableString(t.Name), nullableString(t.Description),
			nullableString(t.Color), nullableString(t.Icon),
			t.Minimum, t.SortOrder, derefBoolTrue(t.Enabled), t.Benefits,
		); err != nil {
			return nil, fmt.Errorf("insert sponsorship tier %q: %w", t.Name, err)
		}
	}

	// 9. OSTIF detail (ostif only)
	if input.OSTIFDetail != nil {
		d := input.OSTIFDetail
		if _, err = tx.Exec(ctx, insertOSTIFDetail,
			i.ID,
			nullableString(d.MonetizationStrategy), nullableString(d.CurrentSecurityStrategy),
			nullableString(d.LicenseType), d.TotalBudgetInCents, d.TermsConditions,
		); err != nil {
			return nil, fmt.Errorf("insert ostif detail: %w", err)
		}
	}

	// 10. Contacts (ostif only)
	for _, c := range input.Contacts {
		if _, err = tx.Exec(ctx, insertContact,
			i.ID, c.ContactType,
			nullableString(c.FirstName), nullableString(c.LastName), nullableString(c.Email),
			nullableString(c.PhoneNumber), nullableString(c.OtherContactOption),
			nullableString(c.PreferredContactMethod),
		); err != nil {
			return nil, fmt.Errorf("insert contact %q: %w", c.ContactType, err)
		}
	}

	// 11. GitHub stats (project only — initialised at zero; updated by the sync cron).
	if i.InitiativeType == "project" {
		if _, err = tx.Exec(ctx, insertGitHubStats, i.ID); err != nil {
			return nil, fmt.Errorf("insert github stats: %w", err)
		}
	}

	// 12. Entity details (entity only)
	if len(input.EntityDetails) > 0 {
		detailsJSON, jsonErr := json.Marshal(input.EntityDetails)
		if jsonErr != nil {
			return nil, fmt.Errorf("marshal entity details: %w", jsonErr)
		}
		if _, err = tx.Exec(ctx, insertEntityDetails,
			i.ID, detailsJSON,
		); err != nil {
			return nil, fmt.Errorf("insert entity details: %w", err)
		}
	}

	if err = tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit initiative create: %w", err)
	}
	return r.GetByID(ctx, i.ID)
}

// Update applies changes to an existing initiative and its child-table rows in a single
// transaction. For each child collection a nil value means "leave unchanged"; a non-nil
// value (even empty) replaces all existing rows with the provided set.
func (r *InitiativeRepository) Update(ctx context.Context, i *models.Initiative, input models.InitiativeUpdateInput) (_ *models.Initiative, retErr error) {
	ctx, span := initiativeTracer.Start(ctx, "db.initiatives.Update")
	defer func() {
		if retErr != nil {
			span.RecordError(retErr)
		}
		span.End()
	}()
	span.SetAttributes(attribute.String("db.initiative_id", i.ID))

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	// 1. Main initiatives row — all scalar and entity-only fields are always written.
	tag, err := tx.Exec(ctx, updateInitiative,
		i.ID, i.Name, nullableString(i.Slug), nullableString(string(i.Status)),
		nullableString(i.Industry), nullableString(i.Description), nullableString(i.Color),
		nullableString(i.LogoURL), nullableString(i.WebsiteURL), nullableString(i.CocURL),
		i.AcceptFunding, nullableString(i.CiiProjectID),
		nullableString(i.EventbriteURL), nullableString(i.ApplicationURL),
		i.EventStartDate, i.EventEndDate,
		nullableString(i.Country), nullableString(i.City), i.IsOnline,
		string(i.DonationMode),
		attributionType(i.Attribution), nullableString(i.Attribution.EntityUID), nullableString(i.BenefitProjectUID),
		nullableString(i.UpdatedBy),
		nullableString(i.Attribution.Name), nullableString(i.Attribution.LogoURL),
	)
	if err != nil {
		return nil, fmt.Errorf("update initiative: %w", slugConflict(err))
	}
	if tag.RowsAffected() == 0 {
		return nil, domain.ErrInitiativeNotFound
	}

	// 2. Goals — nil means no-op; non-nil (even empty) replaces all rows.
	if input.Goals != nil {
		if _, err = tx.Exec(ctx, deleteGoals, i.ID); err != nil {
			return nil, fmt.Errorf("delete goals: %w", err)
		}
		for _, g := range input.Goals {
			if _, err = tx.Exec(ctx, insertGoal,
				i.ID, g.Name, g.AmountInCents,
				nullableString(g.Allocation), nullableString(g.RepoLink), nullableString(g.Description),
				nullableString(g.Color), nullableString(g.Icon), g.SortOrder,
			); err != nil {
				return nil, fmt.Errorf("insert goal %q: %w", g.Name, err)
			}
		}
	}

	// 3. Beneficiaries
	if input.Beneficiaries != nil {
		if _, err = tx.Exec(ctx, deleteBeneficiaries, i.ID); err != nil {
			return nil, fmt.Errorf("delete beneficiaries: %w", err)
		}
		for _, b := range input.Beneficiaries {
			if _, err = tx.Exec(ctx, insertBeneficiary,
				i.ID, nullableString(b.Name), nullableString(b.Email),
			); err != nil {
				return nil, fmt.Errorf("insert beneficiary %q: %w", b.Email, err)
			}
		}
	}

	// 4. Custom websites
	if input.CustomWebsites != nil {
		if _, err = tx.Exec(ctx, deleteCustomWebsites, i.ID); err != nil {
			return nil, fmt.Errorf("delete custom websites: %w", err)
		}
		for _, w := range input.CustomWebsites {
			if _, err = tx.Exec(ctx, insertCustomWebsite,
				i.ID, nullableString(w.Name), w.URL,
			); err != nil {
				return nil, fmt.Errorf("insert custom website %q: %w", w.URL, err)
			}
		}
	}

	// 5. Contributors
	if input.Contributors != nil {
		if _, err = tx.Exec(ctx, deleteContributors, i.ID); err != nil {
			return nil, fmt.Errorf("delete contributors: %w", err)
		}
		for _, c := range input.Contributors {
			if _, err = tx.Exec(ctx, insertContributor,
				i.ID, nullableString(c.Name), nullableString(c.Email),
			); err != nil {
				return nil, fmt.Errorf("insert contributor %q: %w", c.Email, err)
			}
		}
	}

	// 6. Mentors
	if input.Mentors != nil {
		if _, err = tx.Exec(ctx, deleteMentors, i.ID); err != nil {
			return nil, fmt.Errorf("delete mentors: %w", err)
		}
		for _, m := range input.Mentors {
			if _, err = tx.Exec(ctx, insertMentor,
				i.ID, nullableString(m.Name), nullableString(m.Email),
				nullableString(m.AvatarURL), nullableString(m.Introduction),
			); err != nil {
				return nil, fmt.Errorf("insert mentor %q: %w", m.Email, err)
			}
		}
	}

	// 7. Program info — nil pointer = no-op; non-nil = replace all four sub-tables.
	if input.ProgramInfo != nil {
		for _, q := range []string{deleteProgramTerms, deleteProgramSkills, deleteProgramConfig, deleteProgramCustomTerm} {
			if _, err = tx.Exec(ctx, q, i.ID); err != nil {
				return nil, fmt.Errorf("delete program info: %w", err)
			}
		}
		for idx, term := range input.ProgramInfo.Terms {
			if _, err = tx.Exec(ctx, insertProgramTerm, i.ID, term, idx); err != nil {
				return nil, fmt.Errorf("insert program term %q: %w", term, err)
			}
		}
		for _, skill := range input.ProgramInfo.Skills {
			if _, err = tx.Exec(ctx, insertProgramSkill, i.ID, skill); err != nil {
				return nil, fmt.Errorf("insert program skill %q: %w", skill, err)
			}
		}
		if _, err = tx.Exec(ctx, insertProgramConfig, i.ID, input.ProgramInfo.TermsConditions); err != nil {
			return nil, fmt.Errorf("insert program config: %w", err)
		}
		if ct := input.ProgramInfo.CustomTerm; ct != nil && ct.TermName != "" {
			if _, err = tx.Exec(ctx, insertProgramCustomTerm,
				i.ID, ct.TermName,
				nullableString(ct.StartMonth), nullableString(ct.EndMonth),
				ct.Year,
			); err != nil {
				return nil, fmt.Errorf("insert program custom term: %w", err)
			}
		}
	}

	// 8. Sponsorship tiers
	if input.SponsorshipTiers != nil {
		if _, err = tx.Exec(ctx, deleteSponsorshipTiers, i.ID); err != nil {
			return nil, fmt.Errorf("delete sponsorship tiers: %w", err)
		}
		for _, t := range input.SponsorshipTiers {
			if _, err = tx.Exec(ctx, insertSponsorshipTier,
				i.ID, nullableString(t.Name), nullableString(t.Description),
				nullableString(t.Color), nullableString(t.Icon),
				t.Minimum, t.SortOrder, derefBoolTrue(t.Enabled), t.Benefits,
			); err != nil {
				return nil, fmt.Errorf("insert sponsorship tier %q: %w", t.Name, err)
			}
		}
	}

	// 9. OSTIF detail — nil pointer = no-op; non-nil = replace.
	if input.OSTIFDetail != nil {
		if _, err = tx.Exec(ctx, deleteOSTIFDetail, i.ID); err != nil {
			return nil, fmt.Errorf("delete ostif detail: %w", err)
		}
		d := input.OSTIFDetail
		if _, err = tx.Exec(ctx, insertOSTIFDetail,
			i.ID,
			nullableString(d.MonetizationStrategy), nullableString(d.CurrentSecurityStrategy),
			nullableString(d.LicenseType), d.TotalBudgetInCents, d.TermsConditions,
		); err != nil {
			return nil, fmt.Errorf("insert ostif detail: %w", err)
		}
	}

	// 10. Contacts
	if input.Contacts != nil {
		if _, err = tx.Exec(ctx, deleteContacts, i.ID); err != nil {
			return nil, fmt.Errorf("delete contacts: %w", err)
		}
		for _, c := range input.Contacts {
			if _, err = tx.Exec(ctx, insertContact,
				i.ID, c.ContactType,
				nullableString(c.FirstName), nullableString(c.LastName), nullableString(c.Email),
				nullableString(c.PhoneNumber), nullableString(c.OtherContactOption),
				nullableString(c.PreferredContactMethod),
			); err != nil {
				return nil, fmt.Errorf("insert contact %q: %w", c.ContactType, err)
			}
		}
	}

	// 11. Entity details — nil map = no-op; non-nil (even empty) = replace.
	if input.EntityDetails != nil {
		if _, err = tx.Exec(ctx, deleteEntityDetails, i.ID); err != nil {
			return nil, fmt.Errorf("delete entity details: %w", err)
		}
		if len(input.EntityDetails) > 0 {
			detailsJSON, jsonErr := json.Marshal(input.EntityDetails)
			if jsonErr != nil {
				return nil, fmt.Errorf("marshal entity details: %w", jsonErr)
			}
			if _, err = tx.Exec(ctx, insertEntityDetails, i.ID, detailsJSON); err != nil {
				return nil, fmt.Errorf("insert entity details: %w", err)
			}
		}
	}

	if err = tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit initiative update: %w", err)
	}
	return r.GetByID(ctx, i.ID)
}

// Delete removes an initiative by ID.
func (r *InitiativeRepository) Delete(ctx context.Context, id string) error {
	ctx, span := initiativeTracer.Start(ctx, "db.initiatives.Delete")
	defer span.End()
	span.SetAttributes(attribute.String("db.initiative_id", id))

	tag, err := r.pool.Exec(ctx, "DELETE FROM initiatives WHERE id = $1", id)
	if err != nil {
		span.RecordError(err)
		return fmt.Errorf("delete initiative: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrInitiativeNotFound
	}
	return nil
}

// UpdateStripeProductID patches only the stripe_product_id column for the
// given initiative. Used to auto-heal initiatives with stale/missing Stripe products.
func (r *InitiativeRepository) UpdateStripeProductID(ctx context.Context, id, productID string) error {
	ctx, span := initiativeTracer.Start(ctx, "db.initiatives.UpdateStripeProductID")
	defer span.End()
	span.SetAttributes(
		attribute.String("db.initiative_id", id),
		attribute.String("stripe.product_id", productID),
	)

	tag, err := r.pool.Exec(ctx,
		"UPDATE initiatives SET stripe_product_id = $2 WHERE id = $1",
		id, productID,
	)
	if err != nil {
		span.RecordError(err)
		return fmt.Errorf("update stripe product id: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrInitiativeNotFound
	}
	return nil
}

// UpdateAttribution patches only the attribution columns and updated_by, and
// only while the initiative is submitted. The status check is in the WHERE
// clause so an approval that lands after the caller's read can't be
// overwritten or followed by a re-attribution (lfx-crowdfunding#369 review).
func (r *InitiativeRepository) UpdateAttribution(ctx context.Context, id string, a models.Attribution, updatedBy string) error {
	ctx, span := initiativeTracer.Start(ctx, "db.initiatives.UpdateAttribution")
	defer span.End()
	span.SetAttributes(attribute.String("db.initiative_id", id))

	tag, err := r.pool.Exec(ctx, `
		UPDATE initiatives SET
		    attributed_to_type     = $2,
		    attributed_to_uid      = $3,
		    attributed_to_name     = $4,
		    attributed_to_logo_url = $5,
		    updated_by             = $6
		WHERE id = $1 AND lower(status) = 'submitted'`,
		id, attributionType(a), nullableString(a.EntityUID),
		nullableString(a.Name), nullableString(a.LogoURL), nullableString(updatedBy),
	)
	if err != nil {
		span.RecordError(err)
		return fmt.Errorf("update attribution: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: attribution can only be changed while the initiative is submitted", domain.ErrInvalidInput)
	}
	return nil
}

// ── private helpers ──────────────────────────────────────────────────────────

func (r *InitiativeRepository) listGoals(ctx context.Context, initiativeID string) ([]models.Goal, error) {
	const q = `
		SELECT id, initiative_id, name, amount_in_cents, allocation,
		       repo_link, description, color, icon, sort_order,
		       created_on, updated_on
		FROM initiative_goals
		WHERE initiative_id = $1
		ORDER BY sort_order ASC`

	rows, err := r.pool.Query(ctx, q, initiativeID)
	if err != nil {
		return nil, fmt.Errorf("list goals: %w", err)
	}
	defer rows.Close() //nolint:errcheck
	return scanGoals(rows)
}

// listGoalsForIDs fetches goals for a set of initiative IDs in one query,
// returning a map of initiativeID → []Goal.
func (r *InitiativeRepository) listGoalsForIDs(ctx context.Context, ids []string) (map[string][]models.Goal, error) {
	// Build $1,$2,... placeholders using a Builder to avoid quadratic string copies.
	args := make([]any, len(ids))
	var sb strings.Builder
	for i, id := range ids {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, "$%d", i+1)
		args[i] = id
	}

	q := fmt.Sprintf(`
		SELECT id, initiative_id, name, amount_in_cents, allocation,
		       repo_link, description, color, icon, sort_order,
		       created_on, updated_on
		FROM initiative_goals
		WHERE initiative_id IN (%s)
		ORDER BY initiative_id, sort_order ASC`, sb.String())

	rows, err := r.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list goals for ids: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	result := make(map[string][]models.Goal)
	for rows.Next() {
		g, err := scanGoal(rows)
		if err != nil {
			return nil, fmt.Errorf("scan goal: %w", err)
		}
		result[g.InitiativeID] = append(result[g.InitiativeID], g)
	}
	return result, rows.Err()
}

func scanGoals(rows pgx.Rows) ([]models.Goal, error) {
	goals := []models.Goal{}
	for rows.Next() {
		g, err := scanGoal(rows)
		if err != nil {
			return nil, fmt.Errorf("scan goal: %w", err)
		}
		goals = append(goals, g)
	}
	return goals, rows.Err()
}

func scanGoal(row scanner) (models.Goal, error) {
	var g models.Goal
	var allocation, repoLink, description, color, icon *string
	err := row.Scan(
		&g.ID, &g.InitiativeID, &g.Name, &g.AmountInCents, &allocation,
		&repoLink, &description, &color, &icon, &g.SortOrder,
		&g.CreatedOn, &g.UpdatedOn,
	)
	if err != nil {
		return g, err
	}
	g.Allocation = derefString(allocation)
	g.RepoLink = derefString(repoLink)
	g.Description = derefString(description)
	g.Color = derefString(color)
	g.Icon = derefString(icon)
	return g, nil
}

// ── enrichDetail ──────────────────────────────────────────────────────────────
// enrichDetail loads every child-table collection for a single initiative and
// populates the corresponding fields on i. It is called by GetByID and
// GetBySlug. List does NOT call enrichDetail — it fetches goals only.

func (r *InitiativeRepository) enrichDetail(ctx context.Context, i *models.Initiative) error {
	id := i.ID

	goals, err := r.listGoals(ctx, id)
	if err != nil {
		return err
	}
	i.Goals = goals

	if i.Beneficiaries, err = r.listBeneficiaries(ctx, id); err != nil {
		return err
	}
	if i.CustomWebsites, err = r.listCustomWebsites(ctx, id); err != nil {
		return err
	}
	if i.Contributors, err = r.listContributors(ctx, id); err != nil {
		return err
	}
	if i.Mentors, err = r.listMentors(ctx, id); err != nil {
		return err
	}
	if i.ProgramInfo, err = r.loadProgramInfo(ctx, id); err != nil {
		return err
	}
	if i.SponsorshipTiers, err = r.listSponsorshipTiers(ctx, id); err != nil {
		return err
	}
	if i.OSTIFDetail, err = r.loadOSTIFDetail(ctx, id); err != nil {
		return err
	}
	if i.Contacts, err = r.listContacts(ctx, id); err != nil {
		return err
	}
	if i.EntityDetails, err = r.loadEntityDetails(ctx, id); err != nil {
		return err
	}
	if i.GitHubStats, err = r.loadGitHubStats(ctx, id); err != nil {
		return err
	}
	return nil
}

func (r *InitiativeRepository) listBeneficiaries(ctx context.Context, id string) ([]models.Beneficiary, error) {
	const q = `SELECT id, name, email FROM initiative_beneficiaries WHERE initiative_id = $1 ORDER BY created_on ASC`
	rows, err := r.pool.Query(ctx, q, id)
	if err != nil {
		return nil, fmt.Errorf("list beneficiaries: %w", err)
	}
	defer rows.Close() //nolint:errcheck
	var out []models.Beneficiary
	for rows.Next() {
		var b models.Beneficiary
		var name, email *string
		if err := rows.Scan(&b.ID, &name, &email); err != nil {
			return nil, fmt.Errorf("scan beneficiary: %w", err)
		}
		b.Name = derefString(name)
		b.Email = derefString(email)
		out = append(out, b)
	}
	return out, rows.Err()
}

func (r *InitiativeRepository) listCustomWebsites(ctx context.Context, id string) ([]models.CustomWebsite, error) {
	const q = `SELECT id, name, url FROM initiative_custom_websites WHERE initiative_id = $1 ORDER BY created_on ASC`
	rows, err := r.pool.Query(ctx, q, id)
	if err != nil {
		return nil, fmt.Errorf("list custom websites: %w", err)
	}
	defer rows.Close() //nolint:errcheck
	var out []models.CustomWebsite
	for rows.Next() {
		var w models.CustomWebsite
		var name *string
		if err := rows.Scan(&w.ID, &name, &w.URL); err != nil {
			return nil, fmt.Errorf("scan custom website: %w", err)
		}
		w.Name = derefString(name)
		out = append(out, w)
	}
	return out, rows.Err()
}

func (r *InitiativeRepository) listContributors(ctx context.Context, id string) ([]models.Contributor, error) {
	const q = `SELECT id, name, email FROM initiative_contributors WHERE initiative_id = $1 ORDER BY created_on ASC`
	rows, err := r.pool.Query(ctx, q, id)
	if err != nil {
		return nil, fmt.Errorf("list contributors: %w", err)
	}
	defer rows.Close() //nolint:errcheck
	var out []models.Contributor
	for rows.Next() {
		var c models.Contributor
		var name, email *string
		if err := rows.Scan(&c.ID, &name, &email); err != nil {
			return nil, fmt.Errorf("scan contributor: %w", err)
		}
		c.Name = derefString(name)
		c.Email = derefString(email)
		out = append(out, c)
	}
	return out, rows.Err()
}

func (r *InitiativeRepository) listMentors(ctx context.Context, id string) ([]models.Mentor, error) {
	const q = `SELECT id, name, email, avatar_url, introduction FROM initiative_mentors WHERE initiative_id = $1 ORDER BY created_on ASC`
	rows, err := r.pool.Query(ctx, q, id)
	if err != nil {
		return nil, fmt.Errorf("list mentors: %w", err)
	}
	defer rows.Close() //nolint:errcheck
	var out []models.Mentor
	for rows.Next() {
		var m models.Mentor
		var name, email, avatarURL, introduction *string
		if err := rows.Scan(&m.ID, &name, &email, &avatarURL, &introduction); err != nil {
			return nil, fmt.Errorf("scan mentor: %w", err)
		}
		m.Name = derefString(name)
		m.Email = derefString(email)
		m.AvatarURL = derefString(avatarURL)
		m.Introduction = derefString(introduction)
		out = append(out, m)
	}
	return out, rows.Err()
}

// loadProgramInfo assembles the ProgramInfo from four tables.
// Returns nil when no config row exists (initiative has no program info).
func (r *InitiativeRepository) loadProgramInfo(ctx context.Context, id string) (*models.ProgramInfo, error) {
	var termsConditions bool
	err := r.pool.QueryRow(ctx,
		`SELECT terms_conditions FROM initiative_program_info_config WHERE initiative_id = $1`, id,
	).Scan(&termsConditions)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil // not a mentorship initiative
	}
	if err != nil {
		return nil, fmt.Errorf("load program config: %w", err)
	}

	pi := &models.ProgramInfo{
		Terms:           []string{},
		Skills:          []string{},
		TermsConditions: termsConditions,
	}

	// Terms (ordered by sort_order)
	termRows, err := r.pool.Query(ctx,
		`SELECT term FROM initiative_program_info_terms WHERE initiative_id = $1 ORDER BY sort_order ASC`, id)
	if err != nil {
		return nil, fmt.Errorf("list program terms: %w", err)
	}
	defer termRows.Close() //nolint:errcheck
	for termRows.Next() {
		var t string
		if err := termRows.Scan(&t); err != nil {
			return nil, fmt.Errorf("scan program term: %w", err)
		}
		pi.Terms = append(pi.Terms, t)
	}
	if err := termRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate program terms: %w", err)
	}

	// Skills
	skillRows, err := r.pool.Query(ctx,
		`SELECT skill FROM initiative_program_info_skills WHERE initiative_id = $1 ORDER BY created_on ASC`, id)
	if err != nil {
		return nil, fmt.Errorf("list program skills: %w", err)
	}
	defer skillRows.Close() //nolint:errcheck
	for skillRows.Next() {
		var s string
		if err := skillRows.Scan(&s); err != nil {
			return nil, fmt.Errorf("scan program skill: %w", err)
		}
		pi.Skills = append(pi.Skills, s)
	}
	if err := skillRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate program skills: %w", err)
	}

	// Custom term (0-or-1 row)
	var ct models.ProgramCustomTerm
	var startMonth, endMonth *string
	err = r.pool.QueryRow(ctx,
		`SELECT term_name, start_month, end_month, year FROM initiative_program_info_custom_term WHERE initiative_id = $1`, id,
	).Scan(&ct.TermName, &startMonth, &endMonth, &ct.Year)
	if err == nil && ct.TermName != "" {
		ct.StartMonth = derefString(startMonth)
		ct.EndMonth = derefString(endMonth)
		pi.CustomTerm = &ct
	}

	return pi, nil
}

func (r *InitiativeRepository) listSponsorshipTiers(ctx context.Context, id string) ([]models.SponsorshipTier, error) {
	const q = `SELECT id, name, description, color, icon, minimum, enabled, benefits FROM initiative_sponsorship_tiers WHERE initiative_id = $1 ORDER BY sort_order ASC`
	rows, err := r.pool.Query(ctx, q, id)
	if err != nil {
		return nil, fmt.Errorf("list sponsorship tiers: %w", err)
	}
	defer rows.Close() //nolint:errcheck
	var out []models.SponsorshipTier
	for rows.Next() {
		var t models.SponsorshipTier
		var name, description, color, icon *string
		if err := rows.Scan(&t.ID, &name, &description, &color, &icon, &t.Minimum, &t.Enabled, &t.Benefits); err != nil {
			return nil, fmt.Errorf("scan sponsorship tier: %w", err)
		}
		t.Name = derefString(name)
		t.Description = derefString(description)
		t.Color = derefString(color)
		t.Icon = derefString(icon)
		if t.Benefits == nil {
			t.Benefits = []string{}
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// loadOSTIFDetail returns nil when no row exists.
func (r *InitiativeRepository) loadOSTIFDetail(ctx context.Context, id string) (*models.OSTIFDetail, error) {
	var d models.OSTIFDetail
	var ms, css, lt *string
	err := r.pool.QueryRow(ctx,
		`SELECT monetization_strategy, current_security_strategy, license_type,
		        total_budget_in_cents, terms_conditions
		 FROM initiative_ostif_detail WHERE initiative_id = $1`, id,
	).Scan(&ms, &css, &lt, &d.TotalBudgetInCents, &d.TermsConditions)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load ostif detail: %w", err)
	}
	d.MonetizationStrategy = derefString(ms)
	d.CurrentSecurityStrategy = derefString(css)
	d.LicenseType = derefString(lt)
	return &d, nil
}

func (r *InitiativeRepository) listContacts(ctx context.Context, id string) ([]models.Contact, error) {
	const q = `SELECT id, contact_type, first_name, last_name, email,
	                  phone_number, other_contact_option, preferred_contact_method
	           FROM initiative_contacts WHERE initiative_id = $1 ORDER BY contact_type ASC`
	rows, err := r.pool.Query(ctx, q, id)
	if err != nil {
		return nil, fmt.Errorf("list contacts: %w", err)
	}
	defer rows.Close() //nolint:errcheck
	var out []models.Contact
	for rows.Next() {
		var c models.Contact
		var firstName, lastName, email, phone, other, preferred *string
		if err := rows.Scan(&c.ID, &c.ContactType,
			&firstName, &lastName, &email, &phone, &other, &preferred,
		); err != nil {
			return nil, fmt.Errorf("scan contact: %w", err)
		}
		c.FirstName = derefString(firstName)
		c.LastName = derefString(lastName)
		c.Email = derefString(email)
		c.PhoneNumber = derefString(phone)
		c.OtherContactOption = derefString(other)
		c.PreferredContactMethod = derefString(preferred)
		out = append(out, c)
	}
	return out, rows.Err()
}

// loadEntityDetails returns nil when no row exists.
func (r *InitiativeRepository) loadEntityDetails(ctx context.Context, id string) (map[string]string, error) {
	var raw []byte
	err := r.pool.QueryRow(ctx,
		`SELECT details FROM initiative_entity_details WHERE initiative_id = $1`, id,
	).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load entity details: %w", err)
	}
	var details map[string]string
	if err := json.Unmarshal(raw, &details); err != nil {
		return nil, fmt.Errorf("unmarshal entity details: %w", err)
	}
	return details, nil
}

// loadGitHubStats returns nil when no row exists (non-project initiative types).
func (r *InitiativeRepository) loadGitHubStats(ctx context.Context, id string) (*models.GitHubStats, error) {
	var s models.GitHubStats
	err := r.pool.QueryRow(ctx,
		`SELECT forks, stars, open_issues FROM initiative_github_stats WHERE initiative_id = $1`, id,
	).Scan(&s.Forks, &s.Stars, &s.OpenIssues)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load github stats: %w", err)
	}
	return &s, nil
}

type scanner interface {
	Scan(dest ...any) error
}

func scanInitiative(row scanner) (*models.Initiative, error) {
	i := &models.Initiative{Goals: []models.Goal{}}
	var (
		sourceDynamoTable, slug, status, industry, description, color *string
		logoURL, websiteURL, cocURL, stripePlanID, stripeProductID    *string
		ciiProjectID, jobspringProjectID, stacksIdentifier            *string
		eventbriteURL, applicationURL, country, city                  *string
		acceptFunding, isOnline                                       *bool
		createdOn, updatedOn                                          *time.Time
		sponsorsJSON                                                  []byte
		donationMode                                                  string
		attributedToType                                              string
		attributedToUID, benefitProjectUID                            *string
		attributedToName, attributedToLogoURL                         *string
	)
	err := row.Scan(
		&i.ID, &i.InitiativeType, &sourceDynamoTable, &i.OwnerID,
		&i.Name, &slug, &status, &industry, &description, &color,
		&logoURL, &websiteURL, &cocURL,
		&stripePlanID, &stripeProductID,
		&acceptFunding,
		&ciiProjectID, &jobspringProjectID, &stacksIdentifier,
		&eventbriteURL, &applicationURL, &i.EventStartDate, &i.EventEndDate,
		&country, &city, &isOnline,
		&donationMode,
		&attributedToType, &attributedToUID, &benefitProjectUID,
		&attributedToName, &attributedToLogoURL,
		&createdOn, &updatedOn,
		&i.Financials.TotalRaisedCents,
		&i.Financials.TotalDisbursedCents,
		&i.Financials.AvailableBalanceCents,
		&i.Financials.Supporters,
		&i.Financials.GoalsTotalCents,
		&sponsorsJSON,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrInitiativeNotFound
		}
		return nil, err
	}

	if len(sponsorsJSON) > 0 {
		if err := json.Unmarshal(sponsorsJSON, &i.RawSponsors); err != nil {
			slog.Warn("failed to unmarshal sponsors JSONB", "initiative_id", i.ID, "error", err)
		}
	}

	i.SourceDynamoTable = derefString(sourceDynamoTable)
	i.Slug = derefString(slug)
	i.Status = models.InitiativeStatus(strings.ToLower(derefString(status)))
	i.Industry = derefString(industry)
	i.Description = derefString(description)
	i.Color = derefString(color)
	i.LogoURL = derefString(logoURL)
	i.WebsiteURL = derefString(websiteURL)
	i.CocURL = derefString(cocURL)
	i.StripePlanID = derefString(stripePlanID)
	i.StripeProductID = derefString(stripeProductID)
	i.CiiProjectID = derefString(ciiProjectID)
	i.JobspringProjectID = derefString(jobspringProjectID)
	i.StacksIdentifier = derefString(stacksIdentifier)
	i.EventbriteURL = derefString(eventbriteURL)
	i.ApplicationURL = derefString(applicationURL)
	i.Country = derefString(country)
	i.City = derefString(city)
	i.DonationMode = models.DonationMode(donationMode)
	i.Attribution = models.Attribution{
		Type:      models.AttributionType(attributedToType),
		EntityUID: derefString(attributedToUID),
		Name:      derefString(attributedToName),
		LogoURL:   derefString(attributedToLogoURL),
	}.Canonical()
	i.BenefitProjectUID = derefString(benefitProjectUID)
	if acceptFunding != nil {
		i.AcceptFunding = *acceptFunding
	}
	if isOnline != nil {
		i.IsOnline = *isOnline
	}
	if createdOn != nil {
		i.CreatedOn = *createdOn
	}
	if updatedOn != nil {
		i.UpdatedOn = *updatedOn
	}

	if i.Financials.GoalsTotalCents > 0 {
		i.Financials.FundedPercent = int(i.Financials.TotalRaisedCents * 100 / i.Financials.GoalsTotalCents)
	}

	return i, nil
}

// GetUsersByIDs returns a map of user UUID → User for all IDs provided.
// Missing IDs are absent from the map.
func (r *InitiativeRepository) GetUsersByIDs(ctx context.Context, userIDs []string) (map[string]models.User, error) {
	ctx, span := initiativeTracer.Start(ctx, "db.initiative.GetUsersByIDs")
	defer span.End()

	result := make(map[string]models.User, len(userIDs))
	userIDs = filterValidUUIDs(userIDs)
	if len(userIDs) == 0 {
		return result, nil
	}

	const q = `SELECT id, name, given_name, family_name, avatar_url FROM users WHERE id = ANY($1::uuid[])`
	rows, err := r.pool.Query(ctx, q, userIDs)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("get users by IDs: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	for rows.Next() {
		var u models.User
		var name, givenName, familyName, avatarURL *string
		if err := rows.Scan(&u.ID, &name, &givenName, &familyName, &avatarURL); err != nil {
			span.RecordError(err)
			return nil, fmt.Errorf("scan user: %w", err)
		}
		if name != nil {
			u.Name = *name
		}
		if givenName != nil {
			u.GivenName = *givenName
		}
		if familyName != nil {
			u.FamilyName = *familyName
		}
		if avatarURL != nil {
			u.AvatarURL = *avatarURL
		}
		result[u.ID] = u
	}
	if err := rows.Err(); err != nil {
		span.RecordError(err)
		return result, fmt.Errorf("iterate users: %w", err)
	}
	return result, nil
}

// GetUsersByLegacyIDs returns a map of legacy_user_id → User for all IDs provided.
// The Ledger service identifies users by their Auth0 subject (legacy_user_id),
// so this method queries by that column rather than the internal UUID primary key.
// Missing IDs are absent from the map.
func (r *InitiativeRepository) GetUsersByLegacyIDs(ctx context.Context, legacyIDs []string) (map[string]models.User, error) {
	ctx, span := initiativeTracer.Start(ctx, "db.initiative.GetUsersByLegacyIDs")
	defer span.End()

	result := make(map[string]models.User, len(legacyIDs))
	if len(legacyIDs) == 0 {
		return result, nil
	}

	const q = `SELECT legacy_user_id, name, given_name, family_name, avatar_url FROM users WHERE legacy_user_id = ANY($1)`
	rows, err := r.pool.Query(ctx, q, legacyIDs)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("get users by legacy IDs: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	for rows.Next() {
		var (
			u          models.User
			legacyID   *string
			name       *string
			givenName  *string
			familyName *string
			avatarURL  *string
		)
		if err := rows.Scan(&legacyID, &name, &givenName, &familyName, &avatarURL); err != nil {
			span.RecordError(err)
			return nil, fmt.Errorf("scan user: %w", err)
		}
		if legacyID != nil {
			u.LegacyUserID = *legacyID
		}
		if name != nil {
			u.Name = *name
		}
		if givenName != nil {
			u.GivenName = *givenName
		}
		if familyName != nil {
			u.FamilyName = *familyName
		}
		if avatarURL != nil {
			u.AvatarURL = *avatarURL
		}
		if u.LegacyUserID != "" {
			result[u.LegacyUserID] = u
		}
	}
	if err := rows.Err(); err != nil {
		span.RecordError(err)
		return result, fmt.Errorf("iterate users by legacy IDs: %w", err)
	}
	return result, nil
}

// GetInitiativesByIDs returns a map of initiative UUID → Initiative for the given IDs.
// IDs not found in the DB are silently omitted from the result.
func (r *InitiativeRepository) GetInitiativesByIDs(ctx context.Context, ids []string) (map[string]*models.Initiative, error) {
	ctx, span := initiativeTracer.Start(ctx, "db.initiative.GetInitiativesByIDs")
	defer span.End()

	result := make(map[string]*models.Initiative, len(ids))
	ids = filterValidUUIDs(ids)
	if len(ids) == 0 {
		return result, nil
	}

	const q = `SELECT id, name FROM initiatives WHERE id = ANY($1::uuid[])`
	rows, err := r.pool.Query(ctx, q, ids)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("get initiatives by IDs: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	for rows.Next() {
		var i models.Initiative
		if err := rows.Scan(&i.ID, &i.Name); err != nil {
			span.RecordError(err)
			return nil, fmt.Errorf("scan initiative: %w", err)
		}
		result[i.ID] = &i
	}
	if err := rows.Err(); err != nil {
		span.RecordError(err)
		return result, fmt.Errorf("iterate initiatives: %w", err)
	}
	return result, nil
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// derefBoolTrue returns the pointed-to value, or true when the pointer is nil.
// Used for SponsorshipTierInput.Enabled whose DB column defaults to true.
func derefBoolTrue(b *bool) bool {
	if b == nil {
		return true
	}
	return *b
}

func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// attributionType mirrors the attributed_to_type column default: an unset
// type on a directly-constructed model stores as personal rather than an
// empty string, which would bypass DEFAULT and trip the CHECK constraint.
func attributionType(a models.Attribution) string {
	if a.Type == "" {
		return string(models.AttributionPersonal)
	}
	return string(a.Type)
}
