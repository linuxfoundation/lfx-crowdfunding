// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package handler provides HTTP handlers for the initiatives API.
package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain/models"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/infrastructure/clients"
	stripe "github.com/stripe/stripe-go/v85"
)

// ledgerTxnType is the fixed transaction type sent to the Ledger service for
// all charges originating from this service. The source type is the shared
// domain.LedgerSourceTypeStripe constant.
const ledgerTxnType = "credit"

// anonymousDonorName replaces a hidden donor's name in the owner's email (#466).
const anonymousDonorName = "Anonymous"

// WebhookHandler handles inbound Stripe webhook events.
// Signature validation is ALWAYS performed before processing — never skip this check.
type WebhookHandler struct {
	stripeClient     clients.StripeClient
	ledgerClient     clients.LedgerClient
	donationRepo     domain.DonationRepository
	subscriptionRepo domain.SubscriptionRepository
	emailService     domain.EmailService
	webhookSecret    string
	logger           *slog.Logger
	ackUnimplemented bool                          // when true, reply 200 for known-but-unimplemented events
	v2RaceWindow     time.Duration                 // 0 = a missing v2 donation is always retried; see StripeConfig.V2RaceWindow
	privacy          domain.DonorPrivacyRepository // nil in tests; nil never hides the donor
}

// SetDonorPrivacyRepo wires the anonymity lookup used to hide an anonymous
// donor from the initiative owner's notification email (#466).
func (h *WebhookHandler) SetDonorPrivacyRepo(r domain.DonorPrivacyRepository) {
	h.privacy = r
}

// adminDonor returns the donor name and email for the owner's notification
// email: "Anonymous" and no email when the donor hid their identity. A failed
// lookup hides the donor too. The donor's own receipt is not affected.
func (h *WebhookHandler) adminDonor(lookup func(domain.DonorPrivacyRepository) (bool, error), donorName, donorEmail string) (string, string) {
	if h.privacy == nil {
		return donorName, donorEmail
	}
	anonymous, err := lookup(h.privacy)
	if err != nil {
		h.logger.Warn("donor anonymity lookup failed; hiding donor in admin email", "error", err)
		anonymous = true
	}
	if anonymous {
		return anonymousDonorName, ""
	}
	return donorName, donorEmail
}

// NewWebhookHandler creates a WebhookHandler.
func NewWebhookHandler(
	stripeClient clients.StripeClient,
	ledgerClient clients.LedgerClient,
	donationRepo domain.DonationRepository,
	subscriptionRepo domain.SubscriptionRepository,
	emailService domain.EmailService,
	webhookSecret string,
	logger *slog.Logger,
	ackUnimplemented bool,
	v2RaceWindow time.Duration,
) *WebhookHandler {
	return &WebhookHandler{
		stripeClient:     stripeClient,
		ledgerClient:     ledgerClient,
		donationRepo:     donationRepo,
		subscriptionRepo: subscriptionRepo,
		emailService:     emailService,
		webhookSecret:    webhookSecret,
		logger:           logger,
		ackUnimplemented: ackUnimplemented,
		v2RaceWindow:     v2RaceWindow,
	}
}

// Handle handles POST /crowdfunding/stripe/webhook
// The Stripe-Signature header MUST be validated before any event processing (OWASP).
func (h *WebhookHandler) Handle(w http.ResponseWriter, r *http.Request) {
	const maxBodyBytes = 65536 // 64 KiB
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)

	payload, err := io.ReadAll(r.Body)
	if err != nil {
		h.logger.Error("failed to read webhook body", "error", err)
		http.Error(w, "request body error", http.StatusBadRequest)
		return
	}

	sigHeader := r.Header.Get("Stripe-Signature")
	if sigHeader == "" {
		h.logger.Warn("stripe webhook missing Stripe-Signature header — rejected")
		http.Error(w, "missing signature", http.StatusUnauthorized)
		return
	}

	event, err := h.stripeClient.ConstructWebhookEvent(payload, sigHeader, h.webhookSecret)
	if err != nil {
		h.logger.Warn("stripe webhook signature validation failed", "error", err)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}

	h.dispatch(r, event, w)
}

func (h *WebhookHandler) dispatch(r *http.Request, event stripe.Event, w http.ResponseWriter) {
	h.logger.Info("stripe webhook event received", "type", event.Type, "id", event.ID)

	var err error
	switch event.Type {
	case "payment_intent.succeeded":
		err = h.handlePaymentIntentSucceeded(r, event)
	case "payment_intent.payment_failed":
		err = h.handlePaymentIntentFailed(r, event)
	case "invoice.finalized":
		err = h.handleInvoiceFinalized(r, event)
	case "invoice.payment_succeeded":
		err = h.handleInvoicePaymentSucceeded(r, event)
	case "invoice.payment_failed":
		err = h.handleInvoicePaymentFailed(r, event)
	case "customer.subscription.updated":
		err = h.handleSubscriptionUpdated(r, event)
	case "customer.subscription.deleted":
		err = h.handleSubscriptionDeleted(r, event)
	default:
		h.logger.Info("unhandled stripe event type", "type", event.Type)
		w.WriteHeader(http.StatusOK) // unknown events are acknowledged immediately
		return
	}

	if err == nil {
		w.WriteHeader(http.StatusOK)
		return
	}

	// Not-found errors are permanent — the record will never appear on retry.
	// Return 200 to stop Stripe's 72-hour retry loop. This also absorbs LFF-era
	// events whose Stripe IDs have no matching row in the CF database.
	if errors.Is(err, domain.ErrDonationNotFound) || errors.Is(err, domain.ErrSubscriptionNotFound) {
		h.logger.Warn("stripe webhook: no matching record, acknowledging to prevent retry",
			"type", event.Type, "id", event.ID, "error", err)
		w.WriteHeader(http.StatusOK)
		return
	}

	// Transient error: log and return 500 so Stripe retries.
	// When ackUnimplemented=true (pre-production), suppress retries and ack instead.
	if h.ackUnimplemented {
		h.logger.Warn("suppressing webhook retry (ack_unimplemented=true)",
			"type", event.Type, "id", event.ID, "error", err)
		w.WriteHeader(http.StatusOK)
	} else {
		h.logger.Error("stripe webhook processing failed", "type", event.Type, "id", event.ID, "error", err)
		http.Error(w, "event processing failed", http.StatusInternalServerError)
	}
}

// handlePaymentIntentSucceeded marks the donation succeeded, records the charge ID,
// and posts the completed charge to the Ledger service for accounting and reporting.
func (h *WebhookHandler) handlePaymentIntentSucceeded(r *http.Request, event stripe.Event) error {
	if event.Data == nil {
		return fmt.Errorf("payment_intent.succeeded: event.Data is nil (event_id=%s)", event.ID)
	}
	var pi stripe.PaymentIntent
	if err := json.Unmarshal(event.Data.Raw, &pi); err != nil {
		h.logger.Error("payment_intent.succeeded: unmarshal failed", "event_id", event.ID, "error", err)
		return fmt.Errorf("payment_intent.succeeded: unmarshal: %w", err)
	}
	chargeID := ""
	if pi.LatestCharge != nil {
		chargeID = pi.LatestCharge.ID
	}
	b2bOrgSFID, err := h.donationRepo.UpdateByPaymentIntentID(r.Context(), pi.ID, models.DonationStatusSucceeded, chargeID)
	if err != nil {
		if errors.Is(err, domain.ErrAlreadyProcessed) {
			h.logger.Debug("payment_intent.succeeded: already processed, skipping", "pi_id", pi.ID)
			return nil
		}
		if errors.Is(err, domain.ErrDonationNotFound) {
			// Past the race window the row is never coming: the PI was created
			// by another backend on the same Stripe account (e.g. a local one).
			raceExpired := h.v2RaceWindow > 0 && time.Since(time.Unix(event.Created, 0)) > h.v2RaceWindow
			if pi.Metadata["version"] == "v2" && !raceExpired {
				// INSERT/webhook race: the donation row may not be committed yet.
				// Return a transient error (not wrapping ErrDonationNotFound) so
				// dispatch returns 500 and Stripe retries with its normal backoff.
				h.logger.Warn("payment_intent.succeeded: v2 donation not found — possible INSERT/webhook race, returning error for Stripe retry",
					"pi_id", pi.ID)
				return fmt.Errorf("payment_intent.succeeded: v2 donation not yet committed (pi_id=%s)", pi.ID)
			}
			// Non-v2 (LFF-era events) or v2 past the race window: no row will ever appear — propagate
			// ErrDonationNotFound so dispatch acknowledges with 200 and stops
			// Stripe's 72-hour retry loop.
		}
		if !errors.Is(err, domain.ErrDonationNotFound) {
			h.logger.Error("payment_intent.succeeded: DB update failed", "pi_id", pi.ID, "error", err)
		}
		return fmt.Errorf("payment_intent.succeeded: db update: %w", err)
	}
	h.logger.Info("payment_intent.succeeded: donation updated", "pi_id", pi.ID)

	// Post the charge to the Ledger service.
	// Only v2 charges (initiated by this service) are posted — v1 charges from
	// LFF are handled by the Ledger-service's own webhook to avoid double-recording.
	if pi.Metadata["version"] != "v2" {
		h.logger.Debug("payment_intent.succeeded: not a v2 charge, skipping ledger post",
			"pi_id", pi.ID, "version", pi.Metadata["version"])
		return nil
	}
	initiativeID := pi.Metadata["initiative_id"]
	userID := pi.Metadata["user_id"]
	if initiativeID == "" || userID == "" {
		h.logger.Warn("payment_intent.succeeded: missing required metadata, skipping ledger post",
			"pi_id", pi.ID)
		return nil
	}
	customerID := ""
	if pi.Customer != nil {
		customerID = pi.Customer.ID
	}
	amount := int(pi.Amount)
	donorEmail := pi.Metadata["donor_email"]
	// Use the charge ID as the stable deduplication key for Ledger; fall back
	// to the PaymentIntent ID when latest_charge is not yet expanded.
	sourceTxnID := chargeID
	if sourceTxnID == "" {
		sourceTxnID = pi.ID
	}
	txn := clients.LedgerTransaction{
		ProjectID: initiativeID,
		UserID:    userID,
		// org_id only appears on PaymentIntents created before the org claim (#405).
		OrganizationID:     pi.Metadata["org_id"],
		OrganizationName:   pi.Metadata["org_name"],
		OrganizationDomain: pi.Metadata["org_domain"],
		// Empty when the post-save b2b_org lookup hasn't matched yet; #412 fills it in later.
		OrganizationSFID: b2bOrgSFID,
		AccountEmail:     donorEmail,
		SourceType:       domain.LedgerSourceTypeStripe,
		SourceTxnID:      sourceTxnID,
		SourceAccountID:  customerID,
		TxnType:          ledgerTxnType,
		TxnCategory:      pi.Metadata["category"],
		Amount:           amount,
		TxnDate:          pi.Created,
	}
	// Ledger post is best-effort: the DB is already marked succeeded, so returning
	// an error would cause Stripe to retry — but the retry hits ErrAlreadyProcessed
	// and skips this path entirely. Log the failure and continue.
	if err := h.ledgerClient.PostTransaction(r.Context(), txn); err != nil {
		h.logger.Error("payment_intent.succeeded: failed to post transaction to ledger",
			"pi_id", pi.ID, "error", err)
	} else {
		h.logger.Info("payment_intent.succeeded: transaction posted to ledger",
			"pi_id", pi.ID, "initiative_id", initiativeID)
	}

	// Send donor confirmation and admin notification emails.
	// Email failures are logged but do not fail the webhook — the payment is
	// already recorded; a missing receipt is not a reason to retry the event.
	initiativeURL := ""
	if slug := pi.Metadata["initiative_slug"]; slug != "" {
		initiativeURL = h.emailService.InitiativeURL(slug)
	}
	amountFormatted := fmt.Sprintf("$%.2f", float64(amount)/100)
	donorName := pi.Metadata["donor_name"]
	if donorName == "" {
		donorName = donorEmail
	}
	initiativeName := pi.Metadata["initiative_name"]
	if initiativeName == "" {
		initiativeName = initiativeID
	}
	category := pi.Metadata["category"]
	orgName := pi.Metadata["org_name"]
	ownerName := pi.Metadata["owner_name"]
	payment := paymentLabel(pi.Metadata["payment_method"])
	donationType := "One-time"
	if donorEmail != "" {
		if emailErr := h.emailService.SendDonationConfirmationEmail(
			r.Context(), donorEmail, donorName, initiativeName, initiativeURL, amountFormatted, category, orgName, payment, donationType,
		); emailErr != nil {
			h.logger.Warn("payment_intent.succeeded: donor confirmation email failed",
				"pi_id", pi.ID, "error", emailErr)
		}
	}
	adminDonorName, adminDonorEmail := h.adminDonor(func(p domain.DonorPrivacyRepository) (bool, error) {
		return p.IsPaymentIntentAnonymous(r.Context(), pi.ID)
	}, donorName, donorEmail)
	if adminErr := h.emailService.SendDonationAdminNotificationEmail(
		r.Context(), pi.Metadata["owner_email"], ownerName, adminDonorName, adminDonorEmail, initiativeName, initiativeURL, amountFormatted, category, orgName, payment, donationType,
	); adminErr != nil {
		h.logger.Warn("payment_intent.succeeded: admin notification email failed",
			"pi_id", pi.ID, "error", adminErr)
	}
	return nil
}

// handlePaymentIntentFailed marks the donation failed (3DS challenge timed out or card declined).
func (h *WebhookHandler) handlePaymentIntentFailed(r *http.Request, event stripe.Event) error {
	if event.Data == nil {
		return fmt.Errorf("payment_intent.payment_failed: event.Data is nil (event_id=%s)", event.ID)
	}
	var pi stripe.PaymentIntent
	if err := json.Unmarshal(event.Data.Raw, &pi); err != nil {
		h.logger.Error("payment_intent.payment_failed: unmarshal failed", "event_id", event.ID, "error", err)
		return fmt.Errorf("payment_intent.payment_failed: unmarshal: %w", err)
	}
	if _, err := h.donationRepo.UpdateByPaymentIntentID(r.Context(), pi.ID, models.DonationStatusFailed, ""); err != nil {
		if errors.Is(err, domain.ErrAlreadyProcessed) {
			h.logger.Debug("payment_intent.payment_failed: already processed, skipping", "pi_id", pi.ID)
			return nil
		}
		if !errors.Is(err, domain.ErrDonationNotFound) {
			h.logger.Error("payment_intent.payment_failed: DB update failed", "pi_id", pi.ID, "error", err)
		}
		return fmt.Errorf("payment_intent.payment_failed: db update: %w", err)
	}
	h.logger.Info("payment_intent.payment_failed: donation updated", "pi_id", pi.ID)
	return nil
}

// handleInvoicePaymentSucceeded activates a subscription after its first (or renewal) invoice succeeds.
// For v2 subscriptions it also posts the charge to the Ledger service and sends donor + admin emails.
func (h *WebhookHandler) handleInvoicePaymentSucceeded(r *http.Request, event stripe.Event) error {
	if event.Data == nil {
		return fmt.Errorf("invoice.payment_succeeded: event.Data is nil (event_id=%s)", event.ID)
	}
	var inv stripe.Invoice
	if err := json.Unmarshal(event.Data.Raw, &inv); err != nil {
		h.logger.Error("invoice.payment_succeeded: unmarshal failed", "event_id", event.ID, "error", err)
		return fmt.Errorf("invoice.payment_succeeded: unmarshal: %w", err)
	}
	if inv.Parent == nil || inv.Parent.SubscriptionDetails == nil || inv.Parent.SubscriptionDetails.Subscription == nil {
		return nil // not subscription-related; nothing to do
	}
	subID := inv.Parent.SubscriptionDetails.Subscription.ID
	// inv.Parent.SubscriptionDetails.Metadata is a snapshot of the subscription
	// metadata copied at invoice finalization — always present in the webhook payload.
	// Subscription.Metadata is NOT used: the Subscription object in an invoice webhook
	// is an unexpanded reference (only ID populated), so its Metadata map would be empty.
	subMeta := inv.Parent.SubscriptionDetails.Metadata
	if subMeta == nil {
		subMeta = map[string]string{}
	}
	if err := h.subscriptionRepo.UpdateByStripeSubscriptionID(r.Context(), subID, models.SubscriptionStatusActive); err != nil {
		switch {
		case errors.Is(err, domain.ErrAlreadyProcessed):
			h.logger.Debug("invoice.payment_succeeded: already processed, skipping", "sub_id", subID)
			return nil
		case errors.Is(err, domain.ErrSubscriptionCanceled):
			// The charge is real (e.g. paid just before a cancellation that was
			// processed first), so the donor still gets the receipt below.
			h.logger.Info("invoice.payment_succeeded: subscription is canceled, status left unchanged", "sub_id", subID)
		default:
			if !errors.Is(err, domain.ErrSubscriptionNotFound) {
				h.logger.Error("invoice.payment_succeeded: DB update failed",
					"sub_id", subID, "error", err)
			}
			return fmt.Errorf("invoice.payment_succeeded: db update: %w", err)
		}
	} else {
		h.logger.Info("invoice.payment_succeeded: subscription activated", "sub_id", subID)
	}

	// Only v2 subscriptions (created by this service) get email treatment here.
	// v1 LFF subscriptions carry no version metadata; the Ledger service handles
	// all Ledger DB writes via its charge.succeeded webhook for both v1 and v2.
	if subMeta["version"] != "v2" {
		return nil
	}
	initiativeID := subMeta["initiative_id"]
	if initiativeID == "" {
		h.logger.Warn("invoice.payment_succeeded: missing initiative_id in subscription metadata, skipping emails",
			"sub_id", subID)
		return nil
	}
	amount := int(inv.AmountPaid)
	// inv.CustomerEmail can be empty depending on how the Invoice was created.
	// Fall back to the donor_email stored in the subscription metadata snapshot.
	donorEmail := inv.CustomerEmail
	if donorEmail == "" {
		donorEmail = subMeta["donor_email"]
	}
	// The Ledger service posts to the Ledger DB via its own charge.succeeded
	// webhook handler using the correct ch_xxx charge ID. We do not write to
	// the Ledger here to avoid duplicate entries.

	// Send emails — failures are logged but do not fail the webhook.
	initiativeURL := ""
	if slug := subMeta["initiative_slug"]; slug != "" {
		initiativeURL = h.emailService.InitiativeURL(slug)
	}
	amountFormatted := fmt.Sprintf("$%.2f", float64(amount)/100)
	donorName := subMeta["donor_name"]
	if donorName == "" {
		donorName = donorEmail
	}
	initiativeName := subMeta["initiative_name"]
	if initiativeName == "" {
		initiativeName = initiativeID
	}
	category := subMeta["category"]
	orgName := subMeta["org_name"]
	ownerName := subMeta["owner_name"]
	payment := paymentLabel(subMeta["payment_method"])
	donationType := donationTypeLabel(subMeta["frequency"])
	if donorEmail != "" {
		if emailErr := h.emailService.SendDonationConfirmationEmail(
			r.Context(), donorEmail, donorName, initiativeName, initiativeURL, amountFormatted, category, orgName, payment, donationType,
		); emailErr != nil {
			h.logger.Warn("invoice.payment_succeeded: donor confirmation email failed",
				"sub_id", subID, "error", emailErr)
		}
	}
	adminDonorName, adminDonorEmail := h.adminDonor(func(p domain.DonorPrivacyRepository) (bool, error) {
		return p.IsStripeSubscriptionAnonymous(r.Context(), subID)
	}, donorName, donorEmail)
	if adminErr := h.emailService.SendDonationAdminNotificationEmail(
		r.Context(), subMeta["owner_email"], ownerName, adminDonorName, adminDonorEmail, initiativeName, initiativeURL, amountFormatted, category, orgName, payment, donationType,
	); adminErr != nil {
		h.logger.Warn("invoice.payment_succeeded: admin notification email failed",
			"sub_id", subID, "error", adminErr)
	}
	return nil
}

// handleInvoiceFinalized was previously used to stamp version=v2 metadata onto
// a subscription invoice's PaymentIntent so that the Ledger service's
// charge.succeeded webhook could skip posting (to avoid duplicates alongside our
// own invoice.payment_succeeded Ledger write). Now that invoice.payment_succeeded
// no longer writes to Ledger, the Ledger service's charge.succeeded is the sole
// source of Ledger entries. This handler is retained as a no-op guard that returns
// early for subscription invoices so no PI metadata is stamped.
func (h *WebhookHandler) handleInvoiceFinalized(r *http.Request, event stripe.Event) error {
	if event.Data == nil {
		return fmt.Errorf("invoice.finalized: event.Data is nil (event_id=%s)", event.ID)
	}
	var inv stripe.Invoice
	if err := json.Unmarshal(event.Data.Raw, &inv); err != nil {
		h.logger.Error("invoice.finalized: unmarshal failed", "event_id", event.ID, "error", err)
		return fmt.Errorf("invoice.finalized: unmarshal: %w", err)
	}

	// Only handle subscription invoices.
	if inv.Parent == nil || inv.Parent.SubscriptionDetails == nil || inv.Parent.SubscriptionDetails.Subscription == nil {
		return nil
	}
	// The Ledger service's charge.succeeded handler is now the sole writer of
	// Ledger entries for all subscriptions (v1 and v2). No PI metadata stamping
	// is performed here.
	return nil
}

// handleInvoicePaymentFailed marks a subscription past_due when a renewal invoice fails.
// First-invoice failures (billing_reason=subscription_create) are skipped — the subscription
// is already "incomplete" in both Stripe and CF's DB; no update is needed.
func (h *WebhookHandler) handleInvoicePaymentFailed(r *http.Request, event stripe.Event) error {
	if event.Data == nil {
		return fmt.Errorf("invoice.payment_failed: event.Data is nil (event_id=%s)", event.ID)
	}
	var inv stripe.Invoice
	if err := json.Unmarshal(event.Data.Raw, &inv); err != nil {
		h.logger.Error("invoice.payment_failed: unmarshal failed", "event_id", event.ID, "error", err)
		return fmt.Errorf("invoice.payment_failed: unmarshal: %w", err)
	}
	if inv.Parent == nil || inv.Parent.SubscriptionDetails == nil || inv.Parent.SubscriptionDetails.Subscription == nil {
		return nil
	}
	subID := inv.Parent.SubscriptionDetails.Subscription.ID
	// First-invoice failure: subscription is already "incomplete" in both Stripe and CF's DB.
	if inv.BillingReason == stripe.InvoiceBillingReasonSubscriptionCreate {
		h.logger.Info("invoice.payment_failed: first-invoice failure, subscription remains incomplete",
			"sub_id", subID)
		return nil
	}
	if err := h.subscriptionRepo.UpdateByStripeSubscriptionID(r.Context(), subID, models.SubscriptionStatusPastDue); err != nil {
		if errors.Is(err, domain.ErrAlreadyProcessed) {
			h.logger.Debug("invoice.payment_failed: already processed, skipping", "sub_id", subID)
			return nil
		}
		// Stripe sends this together with customer.subscription.deleted after
		// the last retry; when the deletion is processed first, keep canceled.
		if errors.Is(err, domain.ErrSubscriptionCanceled) {
			h.logger.Info("invoice.payment_failed: subscription is canceled, status left unchanged", "sub_id", subID)
			return nil
		}
		if !errors.Is(err, domain.ErrSubscriptionNotFound) {
			h.logger.Error("invoice.payment_failed: DB update failed",
				"sub_id", subID, "error", err)
		}
		return fmt.Errorf("invoice.payment_failed: db update: %w", err)
	}
	h.logger.Info("invoice.payment_failed: subscription marked past_due", "sub_id", subID)
	return nil
}

// handleSubscriptionUpdated handles customer.subscription.updated events.
// It only acts when the update is a cancellation — identified by a non-zero CanceledAt
// and a terminal status (canceled or incomplete_expired). All other updates are ignored.
func (h *WebhookHandler) handleSubscriptionUpdated(r *http.Request, event stripe.Event) error {
	if event.Data == nil {
		return fmt.Errorf("customer.subscription.updated: event.Data is nil (event_id=%s)", event.ID)
	}
	var sub stripe.Subscription
	if err := json.Unmarshal(event.Data.Raw, &sub); err != nil {
		h.logger.Error("customer.subscription.updated: unmarshal failed", "event_id", event.ID, "error", err)
		return fmt.Errorf("customer.subscription.updated: unmarshal: %w", err)
	}
	// Only act on cancellations: canceled_at must be set and the status must be terminal.
	isCancellation := sub.CanceledAt != 0 &&
		(sub.Status == stripe.SubscriptionStatusCanceled || sub.Status == stripe.SubscriptionStatusIncompleteExpired)
	if !isCancellation {
		h.logger.Debug("customer.subscription.updated: not a cancellation, ignoring",
			"sub_id", sub.ID, "status", sub.Status)
		return nil
	}
	return h.handleSubscriptionCanceled(r, sub.ID)
}

// handleSubscriptionDeleted marks a subscription cancelled when Stripe deletes it
// (e.g. after too many failed invoices or an explicit cancellation via the Dashboard).
func (h *WebhookHandler) handleSubscriptionDeleted(r *http.Request, event stripe.Event) error {
	if event.Data == nil {
		return fmt.Errorf("customer.subscription.deleted: event.Data is nil (event_id=%s)", event.ID)
	}
	var sub stripe.Subscription
	if err := json.Unmarshal(event.Data.Raw, &sub); err != nil {
		h.logger.Error("customer.subscription.deleted: unmarshal failed", "event_id", event.ID, "error", err)
		return fmt.Errorf("customer.subscription.deleted: unmarshal: %w", err)
	}
	return h.handleSubscriptionCanceled(r, sub.ID)
}

// handleSubscriptionCanceled writes the canceled status to the database.
// It is the single exit point for both deleted and updated-to-canceled events.
func (h *WebhookHandler) handleSubscriptionCanceled(r *http.Request, subID string) error {
	if err := h.subscriptionRepo.UpdateByStripeSubscriptionID(r.Context(), subID, models.SubscriptionStatusCanceled); err != nil {
		if errors.Is(err, domain.ErrAlreadyProcessed) {
			h.logger.Debug("subscription cancellation: already processed, skipping", "sub_id", subID)
			return nil
		}
		if !errors.Is(err, domain.ErrSubscriptionNotFound) {
			h.logger.Error("subscription cancellation: DB update failed", "sub_id", subID, "error", err)
		}
		return fmt.Errorf("subscription cancellation: db update: %w", err)
	}
	h.logger.Info("subscription cancelled", "sub_id", subID)
	return nil
}

// extractStringOrIDField extracts a string value from a json.RawMessage that is
// either a JSON string ("ch_xxx") or an expanded object ({"id":"ch_xxx",...}).
// Returns "" if raw is nil, null, or neither form.
func extractStringOrIDField(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	// Try bare string first.
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	// Try expanded object: extract the "id" field.
	var obj struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		return obj.ID
	}
	return ""
}

// donationTypeLabel maps a stored frequency metadata value to a human-readable
// label for the donation email Type field.
// Old subscriptions created before frequency was stored in metadata default to
// "Recurring" rather than an incorrect specific frequency.
func donationTypeLabel(frequency string) string {
	switch frequency {
	case "monthly", "month":
		return "Monthly"
	case "yearly", "year", "annual":
		return "Yearly"
	case "weekly", "week":
		return "Weekly"
	case "daily", "day":
		return "Daily"
	default:
		return "Recurring" // safe fallback for old metadata and unexpected values
	}
}

// paymentLabel converts a payment_method metadata value to a human-readable
// label for donation email Payment fields.
// Old charges/subscriptions created before this field was stored default to
// "Credit Card" since only card payments were supported at that time.
func paymentLabel(method string) string {
	switch method {
	case models.PaymentMethodStripe:
		return "Credit Card"
	case models.PaymentMethodInvoice:
		return "Invoice"
	default:
		return "Credit Card"
	}
}
