// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stripe/stripe-go/v85"

	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain/models"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/infrastructure/clients"
)

// ── Stripe ───────────────────────────────────────────────────────────────────

type stripeSource struct {
	api *stripe.Client
}

// ListCharges returns every charge created in [from, to).
func (s stripeSource) ListCharges(ctx context.Context, from, to time.Time) ([]Charge, error) {
	params := &stripe.ChargeListParams{
		CreatedRange: &stripe.RangeQueryParams{GreaterThanOrEqual: from.Unix(), LesserThan: to.Unix()},
	}
	params.Limit = stripe.Int64(100)
	var out []Charge
	for c, err := range s.api.V1Charges.List(ctx, params).All(ctx) {
		if err != nil {
			return nil, fmt.Errorf("list charges: %w", err)
		}
		out = append(out, toCharge(c))
	}
	return out, nil
}

func toCharge(c *stripe.Charge) Charge {
	ch := Charge{
		ID:              c.ID,
		Amount:          c.Amount,
		AmountRefunded:  c.AmountRefunded,
		Disputed:        c.Disputed,
		Status:          string(c.Status),
		Created:         time.Unix(c.Created, 0).UTC(),
		MetadataVersion: c.Metadata["version"],
	}
	if c.PaymentIntent != nil {
		ch.PaymentIntentID = c.PaymentIntent.ID
	}
	return ch
}

func (s stripeSource) Charge(ctx context.Context, id string) (*Charge, error) {
	c, err := s.api.V1Charges.Retrieve(ctx, id, nil)
	if err != nil {
		var se *stripe.Error
		if errors.As(err, &se) && se.HTTPStatusCode == 404 {
			return nil, nil
		}
		return nil, err
	}
	ch := toCharge(c)
	return &ch, nil
}

// ChargeForPaymentIntent returns the payment intent's latest charge. For a
// succeeded intent that is the charge that succeeded.
func (s stripeSource) ChargeForPaymentIntent(ctx context.Context, id string) (*Charge, error) {
	params := &stripe.PaymentIntentRetrieveParams{}
	params.AddExpand("latest_charge")
	pi, err := s.api.V1PaymentIntents.Retrieve(ctx, id, params)
	if err != nil {
		var se *stripe.Error
		if errors.As(err, &se) && se.HTTPStatusCode == 404 {
			return nil, nil
		}
		return nil, err
	}
	if pi.LatestCharge == nil || pi.LatestCharge.ID == "" {
		return nil, nil
	}
	ch := toCharge(pi.LatestCharge)
	if ch.PaymentIntentID == "" {
		ch.PaymentIntentID = pi.ID
	}
	return &ch, nil
}

// InvoiceForPaymentIntent finds the invoice a payment intent paid. Charges no
// longer carry their invoice in current API versions; invoice payments do.
func (s stripeSource) InvoiceForPaymentIntent(ctx context.Context, pi string) (string, error) {
	params := &stripe.InvoicePaymentListParams{
		Payment: &stripe.InvoicePaymentListPaymentParams{Type: stripe.String("payment_intent"), PaymentIntent: stripe.String(pi)},
	}
	for p, err := range s.api.V1InvoicePayments.List(ctx, params).All(ctx) {
		if err != nil {
			return "", err
		}
		if p.Invoice != nil {
			return p.Invoice.ID, nil
		}
	}
	return "", nil
}

// PaymentIntentForInvoice returns the payment intent of the invoice's paid payment.
func (s stripeSource) PaymentIntentForInvoice(ctx context.Context, invoice string) (string, error) {
	params := &stripe.InvoicePaymentListParams{Invoice: stripe.String(invoice), Status: stripe.String("paid")}
	for p, err := range s.api.V1InvoicePayments.List(ctx, params).All(ctx) {
		if err != nil {
			var se *stripe.Error
			if errors.As(err, &se) && se.HTTPStatusCode == 404 {
				return "", nil
			}
			return "", err
		}
		if p.Payment != nil && p.Payment.PaymentIntent != nil {
			return p.Payment.PaymentIntent.ID, nil
		}
	}
	return "", nil
}

// ── Ledger ───────────────────────────────────────────────────────────────────

// ledgerAPI is the part of the Ledger client the reconciler uses. The offline
// lookups are on the concrete client (see cmd/initiatives-api/server.go).
type ledgerAPI interface {
	GetTransactions(ctx context.Context, filter clients.TransactionFilter) (*models.TransactionList, error)
	FindOfflineTransaction(ctx context.Context, projectID, sourceTxnID string) (*models.Transaction, error)
	FindOfflineAdjustment(ctx context.Context, projectID, sourceTxnID string) (*models.Transaction, error)
}

const (
	ledgerPageSize = 100 // the Ledger's maximum perPage
	ledgerMaxPages = 200
)

type ledgerSource struct {
	api ledgerAPI
}

// ListStripeRows returns the Ledger's source_type=stripe rows dated in [from, to].
func (l ledgerSource) ListStripeRows(ctx context.Context, from, to time.Time) ([]LedgerRow, error) {
	seen := map[string]bool{}
	var out []LedgerRow
	for page := 0; page < ledgerMaxPages; page++ {
		list, err := l.api.GetTransactions(ctx, clients.TransactionFilter{
			SourceType: "stripe", StartDate: from, EndDate: to,
			Limit: ledgerPageSize, Offset: page * ledgerPageSize,
		})
		if err != nil {
			return nil, fmt.Errorf("ledger stripe rows page %d: %w", page+1, err)
		}
		for i := range list.Data {
			t := &list.Data[i]
			if seen[t.ID] { // pages are OFFSET-based; a row inserted meanwhile can shift one onto the next page
				continue
			}
			seen[t.ID] = true
			out = append(out, toLedgerRow(t))
		}
		if len(list.Data) < ledgerPageSize || (page+1)*ledgerPageSize >= list.TotalCount {
			return out, nil
		}
	}
	return nil, fmt.Errorf("ledger stripe rows: more than %d pages", ledgerMaxPages)
}

func toLedgerRow(t *models.Transaction) LedgerRow {
	return LedgerRow{
		TxnID:          t.ID,
		SourceTxnID:    t.LedgerSourceTxnID,
		ProjectID:      t.LedgerProjectID,
		UserID:         t.LedgerUserID,
		Amount:         t.AmountCents,
		TxnDate:        t.Date,
		SubscriptionID: t.LedgerSubscriptionID,
	}
}

// LedgerRowsBySourceTxnID returns the stripe rows with this source_txn_id, at any date.
func (l ledgerSource) LedgerRowsBySourceTxnID(ctx context.Context, id string) ([]LedgerRow, error) {
	list, err := l.api.GetTransactions(ctx, clients.TransactionFilter{
		SourceType: "stripe", SourceTxnID: id, Limit: ledgerPageSize,
	})
	if err != nil {
		return nil, err
	}
	out := make([]LedgerRow, 0, len(list.Data))
	for i := range list.Data {
		out = append(out, toLedgerRow(&list.Data[i]))
	}
	return out, nil
}

func (l ledgerSource) OfflineCredit(ctx context.Context, initiativeID, ref string) (*LedgerRow, error) {
	return optionalRow(l.api.FindOfflineTransaction(ctx, initiativeID, ref))
}

func (l ledgerSource) OfflineAdjustment(ctx context.Context, initiativeID, ref string) (*LedgerRow, error) {
	return optionalRow(l.api.FindOfflineAdjustment(ctx, initiativeID, ref))
}

func optionalRow(t *models.Transaction, err error) (*LedgerRow, error) {
	if err != nil || t == nil {
		return nil, err
	}
	row := toLedgerRow(t)
	return &row, nil
}

// lookups joins the Stripe and Ledger per-item calls into the Lookups interface.
type lookups struct {
	stripeSource
	ledgerSource
}

// ── CF database ──────────────────────────────────────────────────────────────

type cfStore struct {
	pool *pgxpool.Pool
}

// Donations returns card (CF v2), invoice-labelled and offline donations created
// in [from, to). CF v2 creates a Stripe payment intent for invoice-labelled
// donations too, so those with a Stripe ID get the same checks as card donations.
// Legacy "card" donations and invoice rows without a Stripe ID predate CF v2 and
// are covered by the Stripe → Ledger check instead.
//
// initiative_id is nullable (ON DELETE SET NULL): a deleted initiative comes back as "".
func (s cfStore) Donations(ctx context.Context, from, to time.Time) ([]CFDonation, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, COALESCE(initiative_id::text, ''), payment_method, COALESCE(status, ''), COALESCE(current_amount_in_cents, 0),
		       COALESCE(stripe_charge_id, ''), COALESCE(stripe_payment_intent_id, ''), COALESCE(source_txn_id, ''), created_on
		FROM crowdfunding.donations
		WHERE created_on >= $1 AND created_on < $2
		  AND (LOWER(payment_method) IN ($3, $4)
		       OR (LOWER(payment_method) = $5
		           AND (COALESCE(stripe_charge_id, '') <> '' OR COALESCE(stripe_payment_intent_id, '') <> '')))`,
		from, to, models.PaymentMethodStripe, models.PaymentMethodOffline, models.PaymentMethodInvoice)
	if err != nil {
		return nil, fmt.Errorf("list donations: %w", err)
	}
	defer rows.Close()
	var out []CFDonation
	for rows.Next() {
		var d CFDonation
		if err := rows.Scan(&d.ID, &d.InitiativeID, &d.PaymentMethod, &d.Status, &d.AmountCents,
			&d.StripeChargeID, &d.StripePaymentIntentID, &d.SourceTxnID, &d.CreatedOn); err != nil {
			return nil, fmt.Errorf("scan donation: %w", err)
		}
		d.PaymentMethod = strings.ToLower(d.PaymentMethod)
		out = append(out, d)
	}
	return out, rows.Err()
}

// Adjustments returns ledger_adjustments rows created in [from, to).
func (s cfStore) Adjustments(ctx context.Context, from, to time.Time) ([]CFAdjustment, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, initiative_id, kind, status, amount_cents, source_txn_id, created_on
		FROM crowdfunding.ledger_adjustments
		WHERE created_on >= $1 AND created_on < $2`, from, to)
	if err != nil {
		return nil, fmt.Errorf("list ledger adjustments: %w", err)
	}
	defer rows.Close()
	var out []CFAdjustment
	for rows.Next() {
		var a CFAdjustment
		if err := rows.Scan(&a.ID, &a.InitiativeID, &a.Kind, &a.Status, &a.AmountCents, &a.SourceTxnID, &a.CreatedOn); err != nil {
			return nil, fmt.Errorf("scan ledger adjustment: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
