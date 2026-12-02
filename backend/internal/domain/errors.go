// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package domain defines shared domain errors and repository contracts.
package domain

import (
	"errors"
	"fmt"
)

// Sentinel errors — mapped to HTTP status codes in handler/respond.go.
var (
	ErrInitiativeNotFound    = errors.New("initiative not found")
	ErrDonationNotFound      = errors.New("donation not found")
	ErrSubscriptionNotFound  = errors.New("subscription not found")
	ErrUserNotFound          = errors.New("user not found")
	ErrPaymentMethodNotFound = errors.New("payment method not found")
	// ErrProfileNotSynced signals that the user row exists but is missing required
	// profile data (e.g. email). The caller must PATCH /crowdfunding/me to sync their profile.
	// Maps to 400 Bad Request so the hint message is surfaced to the API client.
	ErrProfileNotSynced    = errors.New("profile not synced")
	ErrInvalidInput        = errors.New("invalid input")
	ErrUnauthorized        = errors.New("unauthorized")
	ErrForbidden           = errors.New("forbidden")
	ErrConflict            = errors.New("resource conflict")
	ErrRateLimitExceeded   = errors.New("rate limit exceeded")
	ErrUpstreamUnavailable = errors.New("upstream service unavailable")
	// ErrAlreadyProcessed is returned by repository update methods (donations and
	// subscriptions) when a record is already in the requested terminal state.
	// Webhook handlers use this to skip idempotent re-processing (e.g. Ledger POST,
	// emails) on Stripe retry events without returning an error.
	ErrAlreadyProcessed = errors.New("already processed")
	// ErrSubscriptionCanceled is returned by UpdateByStripeSubscriptionID when the
	// subscription is canceled and the requested status is another one. Canceled
	// is terminal, so webhook handlers acknowledge the event without retrying.
	ErrSubscriptionCanceled = errors.New("subscription is canceled")
	// ErrExpenseReportNotFound is returned when the Reimbursement Service responds
	// with 404 for a given expense report ID.
	ErrExpenseReportNotFound = errors.New("expense report not found")
	// ErrAnnouncementNotFound is returned when an announcement does not exist or
	// does not belong to the requested initiative.
	ErrAnnouncementNotFound = errors.New("announcement not found")
	// ErrSourceTxnIDTaken means a Ledger source reference is already used by
	// an offline donation or adjustment, or by a Ledger row CF didn't record;
	// the Ledger would drop a second row with it.
	ErrSourceTxnIDTaken = fmt.Errorf("%w: source_txn_id is already recorded", ErrConflict)
)
