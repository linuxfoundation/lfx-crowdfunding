// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package db provides PostgreSQL connection helpers and repositories.
package db

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain/models"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
)

var subscriptionTracer = otel.Tracer("subscriptions-db")

// SubscriptionRepository implements domain.SubscriptionRepository against PostgreSQL.
type SubscriptionRepository struct {
	pool *pgxpool.Pool
}

// NewSubscriptionRepository creates a new SubscriptionRepository.
func NewSubscriptionRepository(pool *pgxpool.Pool) *SubscriptionRepository {
	return &SubscriptionRepository{pool: pool}
}

const subscriptionColumns = `
	id, user_id, initiative_id, org_name, org_domain, category,
	current_amount_in_cents, frequency, status,
	stripe_subscription_id, stripe_subscription_item_id, stripe_price_id,
	created_on, updated_on, anonymous`

func scanSubscription(row scanner) (*models.Subscription, error) {
	s := &models.Subscription{}
	var (
		initiativeID, category                                        *string
		orgName, orgDomain                                            *string
		frequency, status                                             *string
		stripeSubscriptionID, stripeSubscriptionItemID, stripePriceID *string
		createdOn, updatedOn                                          *time.Time
	)
	err := row.Scan(
		&s.ID, &s.UserID, &initiativeID, &orgName, &orgDomain, &category,
		&s.CurrentAmountCents, &frequency, &status,
		&stripeSubscriptionID, &stripeSubscriptionItemID, &stripePriceID,
		&createdOn, &updatedOn, &s.Anonymous,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrSubscriptionNotFound
		}
		return nil, err
	}
	s.InitiativeID = derefString(initiativeID)
	s.OrgName = derefString(orgName)
	s.OrgDomain = derefString(orgDomain)
	s.Category = derefString(category)
	s.Frequency = derefString(frequency)
	s.Status = derefString(status)
	s.StripeSubscriptionID = derefString(stripeSubscriptionID)
	s.StripeSubscriptionItemID = derefString(stripeSubscriptionItemID)
	s.StripePriceID = derefString(stripePriceID)
	if createdOn != nil {
		s.CreatedOn = *createdOn
	}
	if updatedOn != nil {
		s.UpdatedOn = *updatedOn
	}
	return s, nil
}

// GetByID retrieves a subscription by UUID.
func (r *SubscriptionRepository) GetByID(ctx context.Context, id string) (*models.Subscription, error) {
	ctx, span := subscriptionTracer.Start(ctx, "db.subscriptions.GetByID")
	defer span.End()
	span.SetAttributes(attribute.String("db.subscription_id", id))

	q := "SELECT " + subscriptionColumns + " FROM subscriptions WHERE id = $1"
	row := r.pool.QueryRow(ctx, q, id)
	sub, err := scanSubscription(row)
	if err != nil {
		span.RecordError(err)
		return nil, err
	}
	return sub, nil
}

// GetByIDForUser returns a subscription by ID that belongs to the given user,
// enriched with initiative name and logo via a LEFT JOIN. Returns
// ErrSubscriptionNotFound when the subscription does not exist or belongs to a
// different user (the caller should not be able to distinguish the two cases).
func (r *SubscriptionRepository) GetByIDForUser(ctx context.Context, id, userID string) (*models.Subscription, error) {
	ctx, span := subscriptionTracer.Start(ctx, "db.subscriptions.GetByIDForUser")
	defer span.End()
	span.SetAttributes(
		attribute.String("db.subscription_id", id),
		attribute.String("db.user_id", userID),
	)

	const q = `
		SELECT s.id, s.user_id, s.initiative_id, s.org_name, s.org_domain, s.category,
		       s.current_amount_in_cents, s.frequency, s.status,
		       s.stripe_subscription_id, s.stripe_subscription_item_id, s.stripe_price_id,
		       s.created_on, s.updated_on, s.anonymous,
		       COALESCE(i.name, ''), COALESCE(i.logo_url, '')
		FROM subscriptions s
		LEFT JOIN initiatives i ON i.id = s.initiative_id
		WHERE s.id = $1 AND s.user_id = $2`

	row := r.pool.QueryRow(ctx, q, id, userID)
	sub, err := scanSubscriptionWithInitiative(row)
	if err != nil {
		if !errors.Is(err, domain.ErrSubscriptionNotFound) {
			span.RecordError(err)
		}
		return nil, err
	}
	return sub, nil
}

// GetActiveByUserAndInitiative returns any non-terminal subscription for the
// given user + initiative pair (statuses: active, incomplete, past_due).
// Returns ErrSubscriptionNotFound when no such subscription exists.
func (r *SubscriptionRepository) GetActiveByUserAndInitiative(ctx context.Context, userID, initiativeID string) (*models.Subscription, error) {
	ctx, span := subscriptionTracer.Start(ctx, "db.subscriptions.GetActiveByUserAndInitiative")
	defer span.End()
	span.SetAttributes(
		attribute.String("db.user_id", userID),
		attribute.String("db.initiative_id", initiativeID),
	)

	const q = "SELECT " + subscriptionColumns + `
		FROM subscriptions
		WHERE user_id = $1
		  AND initiative_id = $2
		  AND status IN ('active', 'incomplete', 'past_due')
		LIMIT 1`

	row := r.pool.QueryRow(ctx, q, userID, initiativeID)
	sub, err := scanSubscription(row)
	if err != nil {
		if errors.Is(err, domain.ErrSubscriptionNotFound) {
			return nil, domain.ErrSubscriptionNotFound
		}
		span.RecordError(err)
		return nil, err
	}
	return sub, nil
}

// ListByInitiative returns paginated subscriptions for an initiative.
func (r *SubscriptionRepository) ListByInitiative(ctx context.Context, initiativeID string, filter models.SubscriptionFilter) ([]models.Subscription, *models.PaginationMeta, error) {
	ctx, span := subscriptionTracer.Start(ctx, "db.subscriptions.ListByInitiative")
	defer span.End()
	return r.listSubs(ctx, "initiative_id", initiativeID, filter)
}

// ListByUser returns paginated subscriptions for a user, enriched with initiative name and logo.
func (r *SubscriptionRepository) ListByUser(ctx context.Context, userID string, filter models.SubscriptionFilter) ([]models.Subscription, *models.PaginationMeta, error) {
	ctx, span := subscriptionTracer.Start(ctx, "db.subscriptions.ListByUser")
	defer span.End()
	return r.listSubsForUser(ctx, userID, filter)
}

// scanSubscriptionWithInitiative scans a subscription row that includes the LEFT JOINed
// initiative name and logo_url (from listSubsForUser). Both fields use COALESCE so they
// are never NULL even when the referenced initiative is missing.
func scanSubscriptionWithInitiative(row scanner) (*models.Subscription, error) {
	s := &models.Subscription{}
	var (
		initiativeID, category                                        *string
		orgName, orgDomain                                            *string
		frequency, status                                             *string
		stripeSubscriptionID, stripeSubscriptionItemID, stripePriceID *string
		createdOn, updatedOn                                          *time.Time
	)
	err := row.Scan(
		&s.ID, &s.UserID, &initiativeID, &orgName, &orgDomain, &category,
		&s.CurrentAmountCents, &frequency, &status,
		&stripeSubscriptionID, &stripeSubscriptionItemID, &stripePriceID,
		&createdOn, &updatedOn, &s.Anonymous,
		&s.InitiativeName, &s.InitiativeLogoURL,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrSubscriptionNotFound
		}
		return nil, err
	}
	s.InitiativeID = derefString(initiativeID)
	s.OrgName = derefString(orgName)
	s.OrgDomain = derefString(orgDomain)
	s.Category = derefString(category)
	s.Frequency = derefString(frequency)
	s.Status = derefString(status)
	s.StripeSubscriptionID = derefString(stripeSubscriptionID)
	s.StripeSubscriptionItemID = derefString(stripeSubscriptionItemID)
	s.StripePriceID = derefString(stripePriceID)
	if createdOn != nil {
		s.CreatedOn = *createdOn
	}
	if updatedOn != nil {
		s.UpdatedOn = *updatedOn
	}
	return s, nil
}

// listSubsForUser fetches subscriptions for a user, LEFT JOINing initiatives to populate
// InitiativeName and InitiativeLogoURL on each result.
func (r *SubscriptionRepository) listSubsForUser(ctx context.Context, userID string, filter models.SubscriptionFilter) ([]models.Subscription, *models.PaginationMeta, error) {
	limit := filter.Limit
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}

	args := []any{userID}
	clauses := []string{"s.user_id = $1"}
	if filter.Status != "" {
		args = append(args, filter.Status)
		clauses = append(clauses, fmt.Sprintf("s.status = $%d", len(args)))
	}
	where := strings.Join(clauses, " AND ")

	var total int
	if err := r.pool.QueryRow(ctx, fmt.Sprintf("SELECT COUNT(*) FROM subscriptions s WHERE %s", where), args...).Scan(&total); err != nil {
		return nil, nil, fmt.Errorf("count subscriptions: %w", err)
	}

	dataArgs := append(args, limit, offset) //nolint:gocritic // intentional re-slice
	q := fmt.Sprintf(`
		SELECT s.id, s.user_id, s.initiative_id, s.org_name, s.org_domain, s.category,
		       s.current_amount_in_cents, s.frequency, s.status,
		       s.stripe_subscription_id, s.stripe_subscription_item_id, s.stripe_price_id,
		       s.created_on, s.updated_on, s.anonymous,
		       COALESCE(i.name, ''), COALESCE(i.logo_url, '')
		FROM subscriptions s
		LEFT JOIN initiatives i ON i.id = s.initiative_id
		WHERE %s
		ORDER BY s.created_on DESC
		LIMIT $%d OFFSET $%d`,
		where, len(args)+1, len(args)+2)

	rows, err := r.pool.Query(ctx, q, dataArgs...)
	if err != nil {
		return nil, nil, fmt.Errorf("list subscriptions for user: %w", err)
	}
	defer rows.Close()

	var subs []models.Subscription
	for rows.Next() {
		s, err := scanSubscriptionWithInitiative(rows)
		if err != nil {
			return nil, nil, fmt.Errorf("scan subscription: %w", err)
		}
		subs = append(subs, *s)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate subscriptions: %w", err)
	}
	return subs, &models.PaginationMeta{Total: total, Limit: limit, Offset: offset}, nil
}

func (r *SubscriptionRepository) listSubs(ctx context.Context, col, val string, filter models.SubscriptionFilter) ([]models.Subscription, *models.PaginationMeta, error) {
	limit := filter.Limit
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}

	// Build WHERE clause. col is always a hardcoded internal value (never user input).
	args := []any{val}
	clauses := []string{fmt.Sprintf("%s = $1", col)}
	if filter.Status != "" {
		args = append(args, filter.Status)
		clauses = append(clauses, fmt.Sprintf("status = $%d", len(args)))
	}
	where := strings.Join(clauses, " AND ")

	var total int
	if err := r.pool.QueryRow(ctx, fmt.Sprintf("SELECT COUNT(*) FROM subscriptions WHERE %s", where), args...).Scan(&total); err != nil {
		return nil, nil, fmt.Errorf("count subscriptions: %w", err)
	}

	dataArgs := append(args, limit, offset) //nolint:gocritic // intentional re-slice
	q := fmt.Sprintf("SELECT %s FROM subscriptions WHERE %s ORDER BY created_on DESC LIMIT $%d OFFSET $%d",
		subscriptionColumns, where, len(args)+1, len(args)+2)
	rows, err := r.pool.Query(ctx, q, dataArgs...)
	if err != nil {
		return nil, nil, fmt.Errorf("list subscriptions: %w", err)
	}
	defer rows.Close()

	var subs []models.Subscription
	for rows.Next() {
		s, err := scanSubscription(rows)
		if err != nil {
			return nil, nil, fmt.Errorf("scan subscription: %w", err)
		}
		subs = append(subs, *s)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate subscriptions: %w", err)
	}
	return subs, &models.PaginationMeta{Total: total, Limit: limit, Offset: offset}, nil
}

// Create inserts a new subscription row.
func (r *SubscriptionRepository) Create(ctx context.Context, s *models.Subscription) (*models.Subscription, error) {
	ctx, span := subscriptionTracer.Start(ctx, "db.subscriptions.Create")
	defer span.End()

	const q = `
		INSERT INTO subscriptions
		       (user_id, initiative_id, org_name, org_domain, category,
		        current_amount_in_cents, frequency, status,
		        stripe_subscription_id, stripe_subscription_item_id, stripe_price_id,
		        first_paid_at, anonymous)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,
		        -- Created active: Stripe charged the first invoice without 3DS. The
		        -- invoice webhook can land before this INSERT and is not retried.
		        CASE WHEN $12 THEN NOW() END, $13)
		RETURNING ` + subscriptionColumns

	row := r.pool.QueryRow(ctx, q,
		s.UserID, s.InitiativeID,
		nullableString(s.OrgName), nullableString(s.OrgDomain),
		nullableString(s.Category), s.CurrentAmountCents, s.Frequency,
		nullableString(s.Status), nullableString(s.StripeSubscriptionID),
		nullableString(s.StripeSubscriptionItemID), nullableString(s.StripePriceID),
		s.Status == models.SubscriptionStatusActive, s.Anonymous,
	)
	created, err := scanSubscription(row)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("create subscription: %w", err)
	}
	return created, nil
}

// UpdateByStripeSubscriptionID is called by the Stripe webhook to advance
// the subscription status (e.g. incomplete → active, active → past_due).
// Returns ErrAlreadyProcessed if the subscription is already in the target
// status (enabling idempotent webhook retries), ErrSubscriptionCanceled if it
// is canceled and the target is another status, or ErrSubscriptionNotFound.
func (r *SubscriptionRepository) UpdateByStripeSubscriptionID(ctx context.Context, stripeSubID, status string) error {
	ctx, span := subscriptionTracer.Start(ctx, "db.subscriptions.UpdateByStripeSubscriptionID")
	defer span.End()
	span.SetAttributes(
		attribute.String("db.stripe_subscription_id", stripeSubID),
		attribute.String("db.status", status),
	)

	// Active means an invoice was paid: stamp the first payment, which the Org
	// lens uses to keep paid cancellations and drop never-paid ones. Separate
	// from the status update so a row already active (no status change) still
	// gets it, without changing the ErrAlreadyProcessed result.
	if status == models.SubscriptionStatusActive {
		if _, err := r.pool.Exec(ctx, `
			UPDATE subscriptions SET first_paid_at = NOW()
			WHERE stripe_subscription_id = $1 AND first_paid_at IS NULL`, stripeSubID); err != nil {
			span.RecordError(err)
			return fmt.Errorf("set subscription first_paid_at: %w", err)
		}
	}

	// Canceled is terminal: Stripe never reactivates a canceled subscription, and
	// it sends invoice.payment_failed and customer.subscription.deleted together
	// after the last retry, so a late invoice event must not overwrite canceled.
	const q = `
		UPDATE subscriptions SET status = $2, updated_on = NOW()
		WHERE stripe_subscription_id = $1
		  AND status IS DISTINCT FROM $2
		  AND status IS DISTINCT FROM 'canceled'`

	tag, err := r.pool.Exec(ctx, q, stripeSubID, status)
	if err != nil {
		span.RecordError(err)
		return fmt.Errorf("update subscription by stripe id: %w", err)
	}
	if tag.RowsAffected() == 0 {
		var total, canceled int
		if err := r.pool.QueryRow(ctx, `
			SELECT count(*), count(*) FILTER (WHERE status = 'canceled')
			FROM subscriptions WHERE stripe_subscription_id = $1`, stripeSubID,
		).Scan(&total, &canceled); err != nil {
			span.RecordError(err)
			return fmt.Errorf("check subscription existence: %w", err)
		}
		if total == 0 {
			return domain.ErrSubscriptionNotFound
		}
		if canceled > 0 && status != models.SubscriptionStatusCanceled {
			return domain.ErrSubscriptionCanceled
		}
		return domain.ErrAlreadyProcessed
	}
	return nil
}

// SetB2BOrgSFID stores the b2b_org SFID matched from the subscription's org domain.
// An SFID already stored is kept, so a late or repeated lookup can't overwrite it.
func (r *SubscriptionRepository) SetB2BOrgSFID(ctx context.Context, id, sfid string) error {
	ctx, span := subscriptionTracer.Start(ctx, "db.subscriptions.SetB2BOrgSFID")
	defer span.End()
	span.SetAttributes(attribute.String("db.subscription_id", id))

	const q = `
		UPDATE subscriptions SET b2b_org_sfid = $2, updated_on = NOW()
		WHERE id = $1 AND b2b_org_sfid IS NULL`

	if _, err := r.pool.Exec(ctx, q, id, sfid); err != nil {
		span.RecordError(err)
		return fmt.Errorf("set subscription b2b_org sfid: %w", err)
	}
	return nil
}

// Update saves changes to a subscription (status, amount, Stripe IDs).
func (r *SubscriptionRepository) Update(ctx context.Context, s *models.Subscription) (*models.Subscription, error) {
	ctx, span := subscriptionTracer.Start(ctx, "db.subscriptions.Update")
	defer span.End()
	span.SetAttributes(attribute.String("db.subscription_id", s.ID))

	const q = `
		UPDATE subscriptions SET
		    status                      = $2,
		    current_amount_in_cents     = $3,
		    stripe_subscription_id      = $4,
		    stripe_subscription_item_id = $5
		WHERE id = $1
		RETURNING ` + subscriptionColumns

	row := r.pool.QueryRow(ctx, q,
		s.ID, nullableString(s.Status), s.CurrentAmountCents,
		nullableString(s.StripeSubscriptionID), nullableString(s.StripeSubscriptionItemID),
	)
	updated, err := scanSubscription(row)
	if err != nil {
		span.RecordError(err)
		return nil, err
	}
	return updated, nil
}
