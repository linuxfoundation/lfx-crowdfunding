// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Severity of a finding. Discrepancies are what the Datadog monitor alerts on;
// notices are reported but expected (lfx-crowdfunding#519: Ledger never records
// refunds or disputes, so v1 only lists them).
const (
	severityDiscrepancy = "discrepancy"
	severityNotice      = "notice"
)

// Finding types.
const (
	// Stripe → Ledger
	findingMissingInLedger = "missing_in_ledger" // succeeded charge with no Ledger row
	findingAmountMismatch  = "amount_mismatch"   // Ledger amount differs from the charge
	findingDuplicate       = "duplicate_in_ledger"
	findingRefunded        = "refunded_or_disputed" // notice: Ledger still counts the full amount
	// Ledger → Stripe
	findingOrphanInLedger = "orphan_in_ledger" // Ledger Stripe row with no matching charge
	// CF → Ledger / Stripe
	findingCFMissingInLedger = "cf_missing_in_ledger"
	findingCFAmountMismatch  = "cf_amount_mismatch"
	findingCFProjectMismatch = "cf_project_mismatch"
	findingCFNotInStripe     = "cf_not_succeeded_in_stripe"
	findingStuckPending      = "cf_stuck_pending" // offline donation / adjustment never confirmed in Ledger
)

// Charge is the part of a Stripe charge the reconciler needs.
type Charge struct {
	ID              string
	PaymentIntentID string
	Amount          int64
	AmountRefunded  int64
	Disputed        bool
	Status          string // succeeded | pending | failed
	Created         time.Time
	MetadataVersion string // "v2" for charges CF created
}

// LedgerRow is the part of a Ledger row the reconciler needs.
type LedgerRow struct {
	TxnID          string
	SourceTxnID    string
	ProjectID      string
	UserID         string
	Amount         int64
	TxnDate        time.Time
	SubscriptionID string
}

// CFDonation is a CF donation row (card donations made through CF v2, and
// offline donations recorded by approvers).
type CFDonation struct {
	ID                    string
	InitiativeID          string
	PaymentMethod         string // "stripe" | "offline"
	Status                string
	AmountCents           int64
	StripeChargeID        string
	StripePaymentIntentID string
	SourceTxnID           string // offline donations
	CreatedOn             time.Time
}

// CFAdjustment is a CF ledger_adjustments row (returns and payouts, #489).
type CFAdjustment struct {
	ID           string
	InitiativeID string
	Kind         string
	Status       string
	AmountCents  int64
	SourceTxnID  string
	CreatedOn    time.Time
}

// Lookups are the per-item calls the reconciler makes only for rows it can't
// match from the bulk lists.
type Lookups interface {
	// InvoiceForPaymentIntent returns the Stripe invoice paid by pi ("" if none).
	InvoiceForPaymentIntent(ctx context.Context, pi string) (string, error)
	// PaymentIntentForInvoice returns the payment intent that paid invoice ("" if none).
	PaymentIntentForInvoice(ctx context.Context, invoice string) (string, error)
	// Charge fetches one charge (nil if it doesn't exist).
	Charge(ctx context.Context, id string) (*Charge, error)
	// ChargeForPaymentIntent fetches a payment intent's latest charge (nil if the
	// intent doesn't exist or was never charged).
	ChargeForPaymentIntent(ctx context.Context, pi string) (*Charge, error)
	// LedgerRowsBySourceTxnID returns the Ledger stripe rows with this
	// source_txn_id, whatever their date.
	LedgerRowsBySourceTxnID(ctx context.Context, id string) ([]LedgerRow, error)
	// OfflineCredit / OfflineAdjustment find CF's offline Ledger rows by reference (nil if absent).
	OfflineCredit(ctx context.Context, initiativeID, sourceTxnID string) (*LedgerRow, error)
	OfflineAdjustment(ctx context.Context, initiativeID, sourceTxnID string) (*LedgerRow, error)
}

// Input is everything fetched for one run. Window is the period being checked:
// charges and CF rows created in it, and Ledger rows dated in it. LedgerRows
// should cover a slightly wider range so rows dated just outside still match.
type Input struct {
	WindowStart, WindowEnd time.Time
	Now                    time.Time
	Charges                []Charge
	LedgerRows             []LedgerRow // source_type = stripe
	Donations              []CFDonation
	Adjustments            []CFAdjustment
}

// Finding is one reported item; it becomes one JSON log line.
type Finding struct {
	Type        string
	Severity    string
	SourceTxnID string // charge / reference the finding is about
	ProjectID   string
	Detail      string
	// Optional context.
	StripeAmount int64
	LedgerAmount int64
	CFAmount     int64
	LedgerTxnIDs []string
	CFID         string
	Date         time.Time
}

// Summary counts a run's results.
type Summary struct {
	ChargesChecked     int
	ChargesMatched     int
	LedgerRowsChecked  int
	DonationsChecked   int
	AdjustmentsChecked int
	Discrepancies      int
	Notices            int
	ByType             map[string]int
}

const stuckPendingAfter = time.Hour

// Reconcile compares the sources and returns findings sorted by type and ID.
// An error means a lookup failed and the run is incomplete.
func Reconcile(ctx context.Context, in Input, look Lookups) ([]Finding, Summary, error) {
	r := &reconciler{in: in, look: look, byID: map[string][]int{}, matched: map[int]bool{},
		haveTxn: map[string]bool{}, fetched: map[string]bool{}}
	r.in.LedgerRows = nil
	r.addRows(in.LedgerRows)
	if err := r.charges(ctx); err != nil {
		return nil, Summary{}, err
	}
	if err := r.orphans(ctx); err != nil {
		return nil, Summary{}, err
	}
	if err := r.donations(ctx); err != nil {
		return nil, Summary{}, err
	}
	if err := r.adjustments(ctx); err != nil {
		return nil, Summary{}, err
	}

	sort.SliceStable(r.findings, func(i, j int) bool {
		if r.findings[i].Type != r.findings[j].Type {
			return r.findings[i].Type < r.findings[j].Type
		}
		return r.findings[i].SourceTxnID < r.findings[j].SourceTxnID
	})
	s := r.summary
	s.ByType = map[string]int{}
	for _, f := range r.findings {
		s.ByType[f.Type]++
		if f.Severity == severityDiscrepancy {
			s.Discrepancies++
		} else {
			s.Notices++
		}
	}
	return r.findings, s, nil
}

type reconciler struct {
	in       Input
	look     Lookups
	byID     map[string][]int // Ledger source_txn_id → row indexes
	matched  map[int]bool     // Ledger rows accounted for by a charge
	chargeBy map[string]*Charge
	haveTxn  map[string]bool // Ledger txn IDs already in in.LedgerRows
	fetched  map[string]bool // source_txn_ids already looked up without a date range
	findings []Finding
	summary  Summary
}

// addRows appends Ledger rows not seen yet and returns their indexes plus the
// indexes of any that were already there.
func (r *reconciler) addRows(rows []LedgerRow) []int {
	var idx []int
	for _, row := range rows {
		if r.haveTxn[row.TxnID] {
			for _, k := range r.byID[row.SourceTxnID] {
				if r.in.LedgerRows[k].TxnID == row.TxnID {
					idx = append(idx, k)
				}
			}
			continue
		}
		r.haveTxn[row.TxnID] = true
		k := len(r.in.LedgerRows)
		r.in.LedgerRows = append(r.in.LedgerRows, row)
		r.byID[row.SourceTxnID] = append(r.byID[row.SourceTxnID], k)
		idx = append(idx, k)
	}
	return idx
}

// fetchRows looks the IDs up in the Ledger without a date range. The bulk list
// only covers the padded window, but a Ledger row can be dated further away:
// CF dates it with the payment intent's creation, and an intent can be
// confirmed or retried days later.
func (r *reconciler) fetchRows(ctx context.Context, ids ...string) ([]int, error) {
	var idx []int
	for _, id := range ids {
		if id == "" { // a missing ID must not match rows whose source_txn_id is empty
			continue
		}
		if r.fetched[id] {
			idx = append(idx, r.byID[id]...)
			continue
		}
		r.fetched[id] = true
		rows, err := r.look.LedgerRowsBySourceTxnID(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("ledger rows for %s: %w", id, err)
		}
		idx = append(idx, r.addRows(rows)...)
	}
	return idx, nil
}

// indexCharge maps the charge's ID, and its payment intent only when the charge
// succeeded. Retry attempts share a payment intent and the successful one can be
// outside the listed range, so a failed attempt must never stand for the intent:
// an unlisted intent goes through the Stripe lookups instead.
func (r *reconciler) indexCharge(c *Charge) {
	r.chargeBy[c.ID] = c
	if c.PaymentIntentID != "" && c.Status == "succeeded" {
		r.chargeBy[c.PaymentIntentID] = c
	}
}

func (r *reconciler) inWindow(t time.Time) bool {
	return !t.Before(r.in.WindowStart) && t.Before(r.in.WindowEnd)
}

func (r *reconciler) add(f Finding) { r.findings = append(r.findings, f) }

// rowsFor returns the Ledger rows recorded for a charge: under its charge ID,
// its payment intent ID, or (only looked up when neither matched) its invoice ID.
// When the bulk list has none, the IDs are looked up in the Ledger without a
// date range before the charge counts as missing.
func (r *reconciler) rowsFor(ctx context.Context, c *Charge) ([]int, error) {
	keys := []string{c.ID, c.PaymentIntentID}
	var idx []int
	for _, k := range keys {
		if k != "" {
			idx = append(idx, r.byID[k]...)
		}
	}
	if len(idx) > 0 {
		return idx, nil
	}
	if c.PaymentIntentID != "" {
		inv, err := r.look.InvoiceForPaymentIntent(ctx, c.PaymentIntentID)
		if err != nil {
			return nil, fmt.Errorf("invoice for %s: %w", c.PaymentIntentID, err)
		}
		if inv != "" {
			if idx = r.byID[inv]; len(idx) > 0 {
				return idx, nil
			}
			keys = append(keys, inv)
		}
	}
	return r.fetchRows(ctx, keys...)
}

func (r *reconciler) charges(ctx context.Context) error {
	r.chargeBy = map[string]*Charge{}
	for i := range r.in.Charges {
		c := &r.in.Charges[i]
		r.indexCharge(c)
	}
	for i := range r.in.Charges {
		c := &r.in.Charges[i]
		if c.Status != "succeeded" || !r.inWindow(c.Created) {
			continue
		}
		r.summary.ChargesChecked++
		idx, err := r.rowsFor(ctx, c)
		if err != nil {
			return err
		}
		if len(idx) == 0 {
			r.add(Finding{Type: findingMissingInLedger, Severity: severityDiscrepancy, SourceTxnID: c.ID,
				StripeAmount: c.Amount, Date: c.Created, Detail: chargeKind(c)})
			continue
		}
		r.summary.ChargesMatched++
		var txnIDs []string
		for _, k := range idx {
			r.matched[k] = true
			txnIDs = append(txnIDs, r.in.LedgerRows[k].TxnID)
		}
		row := r.in.LedgerRows[idx[0]]
		if len(idx) > 1 {
			r.add(Finding{Type: findingDuplicate, Severity: severityDiscrepancy, SourceTxnID: c.ID,
				ProjectID: row.ProjectID, LedgerTxnIDs: txnIDs, StripeAmount: c.Amount, Date: c.Created,
				Detail: fmt.Sprintf("%d Ledger rows for one charge", len(idx))})
		}
		if c.AmountRefunded > 0 || c.Disputed {
			r.add(Finding{Type: findingRefunded, Severity: severityNotice, SourceTxnID: c.ID,
				ProjectID: row.ProjectID, StripeAmount: c.Amount, LedgerAmount: row.Amount, Date: c.Created,
				Detail: fmt.Sprintf("refunded %d cents, disputed %t", c.AmountRefunded, c.Disputed)})
			continue
		}
		if row.Amount != c.Amount {
			r.add(Finding{Type: findingAmountMismatch, Severity: severityDiscrepancy, SourceTxnID: c.ID,
				ProjectID: row.ProjectID, StripeAmount: c.Amount, LedgerAmount: row.Amount,
				LedgerTxnIDs: txnIDs, Date: c.Created})
		}
	}
	return nil
}

// orphans flags Ledger Stripe rows dated in the window that no charge accounts for.
// Finance's hand-posted rows and rows without a Stripe ID (legacy UUID keys) are skipped.
// Invoice rows dated just outside the window (in the padded range) are checked
// as aliases of in-window charges too, but never reported as orphans.
func (r *reconciler) orphans(ctx context.Context) error {
	for i := range r.in.LedgerRows {
		row := r.in.LedgerRows[i]
		if !isStripeID(row.SourceTxnID) || row.UserID == offlineUserID {
			continue
		}
		inWin := r.inWindow(row.TxnDate)
		if !inWin && !strings.HasPrefix(row.SourceTxnID, "in_") {
			continue
		}
		if inWin {
			r.summary.LedgerRowsChecked++
		}
		if r.matched[i] {
			continue
		}
		ok, c, err := r.knownCharge(ctx, row.SourceTxnID)
		if err != nil {
			return err
		}
		if !ok {
			if inWin {
				r.add(Finding{Type: findingOrphanInLedger, Severity: severityDiscrepancy, SourceTxnID: row.SourceTxnID,
					ProjectID: row.ProjectID, LedgerAmount: row.Amount, LedgerTxnIDs: []string{row.TxnID}, Date: row.TxnDate})
			}
			continue
		}
		// An invoice row whose charge (listed, so created in the window) is also
		// recorded under its own ID counts the payment twice.
		if c != nil {
			others := append(append([]int{}, r.byID[c.ID]...), r.byID[c.PaymentIntentID]...)
			if len(others) > 0 {
				ids := []string{row.TxnID}
				for _, k := range others {
					ids = append(ids, r.in.LedgerRows[k].TxnID)
				}
				r.add(Finding{Type: findingDuplicate, Severity: severityDiscrepancy, SourceTxnID: c.ID,
					ProjectID: row.ProjectID, LedgerTxnIDs: ids, StripeAmount: c.Amount, Date: c.Created,
					Detail: "recorded under invoice " + row.SourceTxnID + " and under the charge"})
			}
		}
	}
	return nil
}

// knownCharge reports whether a Ledger row's Stripe ID belongs to a succeeded charge:
// one already listed, an invoice paid by one, or one created outside the window.
// The charge is returned when it is one of the listed charges.
func (r *reconciler) knownCharge(ctx context.Context, id string) (bool, *Charge, error) {
	if c, ok := r.chargeBy[id]; ok {
		return c.Status == "succeeded", c, nil
	}
	switch {
	case strings.HasPrefix(id, "in_"):
		pi, err := r.look.PaymentIntentForInvoice(ctx, id)
		if err != nil {
			return false, nil, fmt.Errorf("payment intent for %s: %w", id, err)
		}
		if c, ok := r.chargeBy[pi]; ok {
			return c.Status == "succeeded", c, nil
		}
		return pi != "", nil, nil // paid, by a charge outside the window
	case strings.HasPrefix(id, "ch_"):
		c, err := r.look.Charge(ctx, id)
		if err != nil {
			return false, nil, fmt.Errorf("charge %s: %w", id, err)
		}
		return c != nil && c.Status == "succeeded", nil, nil
	case strings.HasPrefix(id, "pi_"):
		// Not among the listed charges' payment intents: its charge may be outside the window.
		c, err := r.look.ChargeForPaymentIntent(ctx, id)
		if err != nil {
			return false, nil, fmt.Errorf("charge for %s: %w", id, err)
		}
		return c != nil && c.Status == "succeeded", nil, nil
	}
	return false, nil, nil
}

func (r *reconciler) donations(ctx context.Context) error {
	for _, d := range r.in.Donations {
		if !r.inWindow(d.CreatedOn) {
			continue
		}
		switch d.PaymentMethod {
		case "stripe", "invoice": // invoice-labelled CF v2 donations are Stripe payment intents too
			if d.Status != "succeeded" {
				continue
			}
			r.summary.DonationsChecked++
			if err := r.cardDonation(ctx, d); err != nil {
				return err
			}
		case "offline":
			r.summary.DonationsChecked++
			if err := r.offline(ctx, d.ID, d.InitiativeID, d.SourceTxnID, d.Status, d.AmountCents, d.CreatedOn, false); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *reconciler) cardDonation(ctx context.Context, d CFDonation) error {
	ref := firstNonEmpty(d.StripeChargeID, d.StripePaymentIntentID)
	var idx []int
	for _, id := range []string{d.StripeChargeID, d.StripePaymentIntentID} {
		if id != "" {
			idx = append(idx, r.byID[id]...)
		}
	}
	if len(idx) == 0 {
		var err error
		if idx, err = r.fetchRows(ctx, d.StripeChargeID, d.StripePaymentIntentID); err != nil {
			return err
		}
	}
	if len(idx) == 0 {
		r.add(Finding{Type: findingCFMissingInLedger, Severity: severityDiscrepancy, SourceTxnID: ref,
			ProjectID: d.InitiativeID, CFAmount: d.AmountCents, CFID: d.ID, Date: d.CreatedOn,
			Detail: "succeeded card donation has no Ledger row"})
	} else {
		row := r.in.LedgerRows[idx[0]]
		if row.Amount != d.AmountCents {
			r.add(Finding{Type: findingCFAmountMismatch, Severity: severityDiscrepancy, SourceTxnID: ref,
				ProjectID: d.InitiativeID, CFAmount: d.AmountCents, LedgerAmount: row.Amount, CFID: d.ID,
				LedgerTxnIDs: []string{row.TxnID}, Date: d.CreatedOn})
		}
		// An empty initiative means it was deleted (donations.initiative_id is ON DELETE SET NULL).
		if d.InitiativeID != "" && row.ProjectID != d.InitiativeID {
			r.add(Finding{Type: findingCFProjectMismatch, Severity: severityDiscrepancy, SourceTxnID: ref,
				ProjectID: d.InitiativeID, CFID: d.ID, LedgerTxnIDs: []string{row.TxnID}, Date: d.CreatedOn,
				Detail: "Ledger project " + row.ProjectID})
		}
	}
	// CF says succeeded: Stripe must agree.
	var c *Charge
	if d.StripeChargeID != "" {
		c = r.chargeBy[d.StripeChargeID]
	}
	if c == nil && d.StripePaymentIntentID != "" {
		c = r.chargeBy[d.StripePaymentIntentID]
	}
	if c == nil && d.StripeChargeID != "" {
		var err error
		if c, err = r.look.Charge(ctx, d.StripeChargeID); err != nil {
			return fmt.Errorf("charge %s: %w", d.StripeChargeID, err)
		}
	}
	// The stored charge can be a failed attempt whose retry succeeded later (or
	// outside the listed range): the payment intent's latest charge decides.
	if (c == nil || c.Status != "succeeded") && d.StripePaymentIntentID != "" {
		pc, err := r.look.ChargeForPaymentIntent(ctx, d.StripePaymentIntentID)
		if err != nil {
			return fmt.Errorf("charge for %s: %w", d.StripePaymentIntentID, err)
		}
		if pc != nil && (c == nil || pc.Status == "succeeded") {
			c = pc
		}
	}
	if c == nil || c.Status != "succeeded" {
		status := "not found"
		if c != nil {
			status = c.Status
		}
		r.add(Finding{Type: findingCFNotInStripe, Severity: severityDiscrepancy, SourceTxnID: ref,
			ProjectID: d.InitiativeID, CFAmount: d.AmountCents, CFID: d.ID, Date: d.CreatedOn,
			Detail: "Stripe charge " + status})
	}
	return nil
}

func (r *reconciler) adjustments(ctx context.Context) error {
	for _, a := range r.in.Adjustments {
		if !r.inWindow(a.CreatedOn) {
			continue
		}
		r.summary.AdjustmentsChecked++
		// A return or payout takes money out: the Ledger row's amount is negative.
		if err := r.offline(ctx, a.ID, a.InitiativeID, a.SourceTxnID, a.Status, -a.AmountCents, a.CreatedOn, true); err != nil {
			return err
		}
	}
	return nil
}

// offline checks an offline donation or adjustment: pending ones must not stay
// pending, succeeded ones must have their Ledger row with the expected amount.
func (r *reconciler) offline(ctx context.Context, id, initiativeID, ref, status string, wantAmount int64, created time.Time, adjustment bool) error {
	if status != "succeeded" {
		if status == "pending" && r.in.Now.Sub(created) > stuckPendingAfter {
			r.add(Finding{Type: findingStuckPending, Severity: severityDiscrepancy, SourceTxnID: ref,
				ProjectID: initiativeID, CFAmount: wantAmount, CFID: id, Date: created,
				Detail: "still pending after an hour: the Ledger post never confirmed"})
		}
		return nil
	}
	var (
		row *LedgerRow
		err error
	)
	if adjustment {
		row, err = r.look.OfflineAdjustment(ctx, initiativeID, ref)
	} else {
		row, err = r.look.OfflineCredit(ctx, initiativeID, ref)
	}
	if err != nil {
		return fmt.Errorf("offline ledger row %s: %w", ref, err)
	}
	if row == nil {
		r.add(Finding{Type: findingCFMissingInLedger, Severity: severityDiscrepancy, SourceTxnID: ref,
			ProjectID: initiativeID, CFAmount: wantAmount, CFID: id, Date: created,
			Detail: "succeeded offline entry has no Ledger row"})
		return nil
	}
	if row.Amount != wantAmount {
		r.add(Finding{Type: findingCFAmountMismatch, Severity: severityDiscrepancy, SourceTxnID: ref,
			ProjectID: initiativeID, CFAmount: wantAmount, LedgerAmount: row.Amount, CFID: id,
			LedgerTxnIDs: []string{row.TxnID}, Date: created})
	}
	return nil
}

const offlineUserID = "auth0|communitybridge"

func isStripeID(id string) bool {
	return strings.HasPrefix(id, "ch_") || strings.HasPrefix(id, "pi_") || strings.HasPrefix(id, "in_")
}

func chargeKind(c *Charge) string {
	if c.MetadataVersion == "v2" {
		return "CF v2 charge (CF posts one-time donations; Ledger's webhook posts subscription charges)"
	}
	return "legacy charge (Ledger's Stripe webhook should have posted it)"
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
