// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

var (
	wStart = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	wEnd   = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	inWin  = time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
)

type fakeLookups struct {
	invoiceForPI map[string]string
	piForInvoice map[string]string
	charges      map[string]*Charge
	credits      map[string]*LedgerRow // initiative|ref
	adjustments  map[string]*LedgerRow
	piCharges    map[string]*Charge     // payment intent → latest charge
	ledgerBySrc  map[string][]LedgerRow // source_txn_id → rows at any date
	err          error
	calls        int
}

func (f *fakeLookups) ChargeForPaymentIntent(_ context.Context, pi string) (*Charge, error) {
	f.calls++
	return f.piCharges[pi], f.err
}
func (f *fakeLookups) LedgerRowsBySourceTxnID(_ context.Context, id string) ([]LedgerRow, error) {
	f.calls++
	return f.ledgerBySrc[id], f.err
}

func (f *fakeLookups) InvoiceForPaymentIntent(_ context.Context, pi string) (string, error) {
	f.calls++
	return f.invoiceForPI[pi], f.err
}
func (f *fakeLookups) PaymentIntentForInvoice(_ context.Context, in string) (string, error) {
	f.calls++
	return f.piForInvoice[in], f.err
}
func (f *fakeLookups) Charge(_ context.Context, id string) (*Charge, error) {
	f.calls++
	return f.charges[id], f.err
}
func (f *fakeLookups) OfflineCredit(_ context.Context, initiative, ref string) (*LedgerRow, error) {
	f.calls++
	return f.credits[initiative+"|"+ref], f.err
}
func (f *fakeLookups) OfflineAdjustment(_ context.Context, initiative, ref string) (*LedgerRow, error) {
	f.calls++
	return f.adjustments[initiative+"|"+ref], f.err
}

func charge(id, pi string, amount int64) Charge {
	return Charge{ID: id, PaymentIntentID: pi, Amount: amount, Status: "succeeded", Created: inWin}
}

func row(txn, src, project string, amount int64) LedgerRow {
	return LedgerRow{TxnID: txn, SourceTxnID: src, ProjectID: project, UserID: "auth0|donor", Amount: amount, TxnDate: inWin}
}

func reconcile(t *testing.T, in Input, look *fakeLookups) ([]Finding, Summary) {
	t.Helper()
	if in.WindowStart.IsZero() {
		in.WindowStart, in.WindowEnd = wStart, wEnd
	}
	if in.Now.IsZero() {
		in.Now = wEnd.Add(2 * time.Hour)
	}
	if look == nil {
		look = &fakeLookups{}
	}
	f, s, err := Reconcile(context.Background(), in, look)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	return f, s
}

func types(fs []Finding) []string {
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = f.Type + ":" + f.SourceTxnID
	}
	return out
}

func wantTypes(t *testing.T, fs []Finding, want ...string) {
	t.Helper()
	got := types(fs)
	if len(got) != len(want) {
		t.Fatalf("findings = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("findings = %v, want %v", got, want)
		}
	}
}

func TestReconcile_AllMatchedIsClean(t *testing.T) {
	in := Input{
		Charges:    []Charge{charge("ch_1", "pi_1", 500), charge("ch_2", "pi_2", 1000)},
		LedgerRows: []LedgerRow{row("t1", "ch_1", "p1", 500), row("t2", "ch_2", "p2", 1000)},
	}
	fs, s := reconcile(t, in, nil)
	wantTypes(t, fs)
	if s.ChargesChecked != 2 || s.ChargesMatched != 2 || s.LedgerRowsChecked != 2 || s.Discrepancies != 0 {
		t.Fatalf("summary = %+v", s)
	}
}

func TestReconcile_MissingChargeAndOutOfWindowIgnored(t *testing.T) {
	old := charge("ch_old", "pi_old", 500)
	old.Created = wStart.Add(-time.Hour)
	failed := charge("ch_fail", "pi_fail", 500)
	failed.Status = "failed"
	in := Input{Charges: []Charge{charge("ch_1", "pi_1", 500), old, failed}}
	fs, s := reconcile(t, in, nil)
	wantTypes(t, fs, "missing_in_ledger:ch_1")
	if fs[0].Severity != severityDiscrepancy || fs[0].StripeAmount != 500 || s.ChargesChecked != 1 {
		t.Fatalf("finding = %+v, summary = %+v", fs[0], s)
	}
}

func TestReconcile_MatchesByPaymentIntentAndInvoice(t *testing.T) {
	look := &fakeLookups{invoiceForPI: map[string]string{"pi_3": "in_3"}}
	in := Input{
		Charges: []Charge{charge("ch_2", "pi_2", 500), charge("ch_3", "pi_3", 300)},
		LedgerRows: []LedgerRow{
			row("t2", "pi_2", "p", 500), // CF's fallback key when latest_charge wasn't expanded
			row("t3", "in_3", "p", 300), // recorded under the invoice ID only
		},
	}
	fs, s := reconcile(t, in, look)
	wantTypes(t, fs)
	if s.ChargesMatched != 2 {
		t.Fatalf("summary = %+v", s)
	}
}

func TestReconcile_InvoiceLookupOnlyWhenUnmatched(t *testing.T) {
	look := &fakeLookups{}
	in := Input{Charges: []Charge{charge("ch_1", "pi_1", 500)}, LedgerRows: []LedgerRow{row("t1", "ch_1", "p", 500)}}
	reconcile(t, in, look)
	if look.calls != 0 {
		t.Fatalf("lookups = %d, want 0 for a charge matched by ID", look.calls)
	}
}

func TestReconcile_AmountMismatchAndRefundNotice(t *testing.T) {
	refunded := charge("ch_r", "pi_r", 1000)
	refunded.AmountRefunded = 1000
	in := Input{
		Charges:    []Charge{charge("ch_1", "pi_1", 500), refunded},
		LedgerRows: []LedgerRow{row("t1", "ch_1", "p", 400), row("tr", "ch_r", "p", 1000)},
	}
	fs, s := reconcile(t, in, nil)
	wantTypes(t, fs, "amount_mismatch:ch_1", "refunded_or_disputed:ch_r")
	if fs[1].Severity != severityNotice || s.Discrepancies != 1 || s.Notices != 1 {
		t.Fatalf("findings = %+v, summary = %+v", fs, s)
	}
}

func TestReconcile_DuplicateUnderTwoIDs(t *testing.T) {
	// Same payment under the charge and the payment intent.
	in := Input{
		Charges:    []Charge{charge("ch_1", "pi_1", 200)},
		LedgerRows: []LedgerRow{row("t1", "ch_1", "p", 200), row("t2", "pi_1", "p", 200)},
	}
	fs, _ := reconcile(t, in, nil)
	wantTypes(t, fs, "duplicate_in_ledger:ch_1")

	// Same payment under the charge and the invoice (the 2026-06 alias from the baseline).
	look := &fakeLookups{piForInvoice: map[string]string{"in_1": "pi_1"}}
	in.LedgerRows = []LedgerRow{row("t1", "ch_1", "p", 200), row("t2", "in_1", "p", 200)}
	fs, _ = reconcile(t, in, look)
	wantTypes(t, fs, "duplicate_in_ledger:ch_1")
	if len(fs[0].LedgerTxnIDs) != 2 {
		t.Fatalf("ledger txn ids = %v", fs[0].LedgerTxnIDs)
	}
}

func TestReconcile_Orphans(t *testing.T) {
	look := &fakeLookups{
		charges:      map[string]*Charge{"ch_before": {ID: "ch_before", Status: "succeeded"}},
		piForInvoice: map[string]string{"in_paid": "pi_elsewhere"},
	}
	finance := row("tf", "ch_finance", "p", 100)
	finance.UserID = offlineUserID
	outside := row("to", "ch_gone_old", "p", 100)
	outside.TxnDate = wStart.Add(-time.Hour)
	in := Input{LedgerRows: []LedgerRow{
		row("t1", "ch_gone", "p", 100),     // no such charge: orphan
		row("t2", "ch_before", "p", 100),   // charge created before the window: fine
		row("t3", "in_paid", "p", 100),     // invoice paid by a charge outside the window: fine
		row("t4", "in_unpaid", "p", 100),   // invoice with no paid payment: orphan
		row("t5", "a1b2c3d4-uuid", "p", 1), // legacy UUID key: skipped
		finance,                            // hand-posted: skipped
		outside,                            // dated before the window: skipped
	}}
	fs, s := reconcile(t, in, look)
	wantTypes(t, fs, "orphan_in_ledger:ch_gone", "orphan_in_ledger:in_unpaid")
	if s.LedgerRowsChecked != 4 {
		t.Fatalf("ledger rows checked = %d, want 4", s.LedgerRowsChecked)
	}
}

func TestReconcile_CardDonations(t *testing.T) {
	look := &fakeLookups{charges: map[string]*Charge{"ch_late": {ID: "ch_late", Status: "succeeded"}}}
	d := func(id, ch, pi, initiative string, amount int64) CFDonation {
		return CFDonation{ID: id, InitiativeID: initiative, PaymentMethod: "stripe", Status: "succeeded",
			AmountCents: amount, StripeChargeID: ch, StripePaymentIntentID: pi, CreatedOn: inWin}
	}
	failedCharge := charge("ch_f", "pi_f", 900)
	failedCharge.Status = "failed"
	in := Input{
		Charges: []Charge{charge("ch_ok", "pi_ok", 500), charge("ch_amt", "pi_amt", 500), charge("ch_proj", "pi_proj", 500),
			charge("ch_miss", "pi_miss", 700), failedCharge},
		LedgerRows: []LedgerRow{row("t1", "ch_ok", "p1", 500), row("t2", "ch_amt", "p1", 400), row("t3", "pi_proj", "pX", 500),
			row("t4", "ch_late", "p1", 100), row("t5", "ch_f", "p1", 900)},
		Donations: []CFDonation{
			d("d1", "ch_ok", "pi_ok", "p1", 500),
			d("d2", "ch_amt", "pi_amt", "p1", 500),
			d("d3", "ch_proj", "pi_proj", "p1", 500),
			d("d4", "ch_miss", "pi_miss", "p1", 700),
			d("d5", "ch_late", "", "p1", 100), // charge outside the listed range: looked up
			d("d6", "ch_f", "pi_f", "p1", 900),
			{ID: "d7", PaymentMethod: "stripe", Status: "pending", CreatedOn: inWin}, // not succeeded: skipped
		},
	}
	fs, s := reconcile(t, in, look)
	wantTypes(t, fs,
		"amount_mismatch:ch_amt", // Stripe → Ledger also sees it
		"cf_amount_mismatch:ch_amt",
		"cf_missing_in_ledger:ch_miss",
		"cf_not_succeeded_in_stripe:ch_f",
		"cf_project_mismatch:ch_proj",
		"missing_in_ledger:ch_miss",
		"orphan_in_ledger:ch_f", // the Ledger counts a charge Stripe never collected
	)
	if s.DonationsChecked != 6 {
		t.Fatalf("donations checked = %d, want 6", s.DonationsChecked)
	}
}

func TestReconcile_OfflineDonationsAndAdjustments(t *testing.T) {
	look := &fakeLookups{
		credits:     map[string]*LedgerRow{"p1|WIRE-1": {TxnID: "t1", Amount: 100000}, "p1|WIRE-2": {TxnID: "t2", Amount: 1}},
		adjustments: map[string]*LedgerRow{"p1|RET-1": {TxnID: "t3", Amount: -150000}},
	}
	old := inWin.Add(-3 * time.Hour)
	in := Input{
		Now: inWin.Add(30 * time.Minute),
		Donations: []CFDonation{
			{ID: "o1", InitiativeID: "p1", PaymentMethod: "offline", Status: "succeeded", AmountCents: 100000, SourceTxnID: "WIRE-1", CreatedOn: inWin},
			{ID: "o2", InitiativeID: "p1", PaymentMethod: "offline", Status: "succeeded", AmountCents: 5000, SourceTxnID: "WIRE-2", CreatedOn: inWin},
			{ID: "o3", InitiativeID: "p1", PaymentMethod: "offline", Status: "succeeded", AmountCents: 5000, SourceTxnID: "WIRE-3", CreatedOn: inWin},
			{ID: "o4", InitiativeID: "p1", PaymentMethod: "offline", Status: "pending", AmountCents: 5000, SourceTxnID: "WIRE-4", CreatedOn: old},
			{ID: "o5", InitiativeID: "p1", PaymentMethod: "offline", Status: "pending", AmountCents: 5000, SourceTxnID: "WIRE-5", CreatedOn: inWin}, // < 1h: fine
		},
		Adjustments: []CFAdjustment{
			{ID: "a1", InitiativeID: "p1", Kind: "return", Status: "succeeded", AmountCents: 150000, SourceTxnID: "RET-1", CreatedOn: inWin},
			{ID: "a2", InitiativeID: "p1", Kind: "payout", Status: "succeeded", AmountCents: 2000, SourceTxnID: "PAY-1", CreatedOn: inWin},
		},
	}
	fs, s := reconcile(t, in, look)
	wantTypes(t, fs,
		"cf_amount_mismatch:WIRE-2",
		"cf_missing_in_ledger:PAY-1",
		"cf_missing_in_ledger:WIRE-3",
		"cf_stuck_pending:WIRE-4",
	)
	if s.DonationsChecked != 5 || s.AdjustmentsChecked != 2 {
		t.Fatalf("summary = %+v", s)
	}
}

func TestReconcile_LookupErrorFailsTheRun(t *testing.T) {
	look := &fakeLookups{err: errors.New("stripe down")}
	in := Input{WindowStart: wStart, WindowEnd: wEnd, Now: wEnd, Charges: []Charge{charge("ch_1", "pi_1", 500)}}
	if _, _, err := Reconcile(context.Background(), in, look); err == nil {
		t.Fatal("expected an error when a lookup fails, so the run doesn't report a false all-clear")
	}
}

func TestReconcile_RetryAttemptsSharePaymentIntent(t *testing.T) {
	// Stripe lists newest first: the successful retry comes before the failed attempt.
	failed := charge("ch_fail", "pi_x", 500)
	failed.Status = "failed"
	failed.Created = inWin.Add(-time.Hour)
	in := Input{
		Charges:    []Charge{charge("ch_ok", "pi_x", 500), failed},
		LedgerRows: []LedgerRow{row("t1", "pi_x", "p1", 500)}, // CF's fallback key
		Donations: []CFDonation{{ID: "d1", InitiativeID: "p1", PaymentMethod: "stripe", Status: "succeeded",
			AmountCents: 500, StripePaymentIntentID: "pi_x", CreatedOn: inWin}},
	}
	fs, s := reconcile(t, in, nil)
	wantTypes(t, fs)
	if s.ChargesMatched != 1 || s.DonationsChecked != 1 {
		t.Fatalf("summary = %+v", s)
	}
}

func TestReconcile_PaymentIntentOutsideTheListedCharges(t *testing.T) {
	look := &fakeLookups{piCharges: map[string]*Charge{
		"pi_old":    {ID: "ch_old", PaymentIntentID: "pi_old", Status: "succeeded"},
		"pi_failed": {ID: "ch_failed", PaymentIntentID: "pi_failed", Status: "failed"},
	}}
	in := Input{
		LedgerRows: []LedgerRow{
			row("t1", "pi_old", "p1", 100),    // charge created before the window: fine
			row("t2", "pi_gone", "p1", 100),   // no such intent: orphan
			row("t3", "pi_failed", "p1", 100), // never collected: orphan
		},
		Donations: []CFDonation{
			{ID: "d1", InitiativeID: "p1", PaymentMethod: "stripe", Status: "succeeded", AmountCents: 100,
				StripePaymentIntentID: "pi_old", CreatedOn: inWin},
			{ID: "d2", InitiativeID: "p1", PaymentMethod: "stripe", Status: "succeeded", AmountCents: 100,
				StripePaymentIntentID: "pi_failed", CreatedOn: inWin},
		},
	}
	fs, _ := reconcile(t, in, look)
	wantTypes(t, fs,
		"cf_not_succeeded_in_stripe:pi_failed",
		"orphan_in_ledger:pi_failed",
		"orphan_in_ledger:pi_gone",
	)
}

func TestReconcile_LedgerRowDatedOutsideThePaddedRange(t *testing.T) {
	// CF dates the Ledger row with the payment intent's creation, days before the charge.
	early := row("t1", "pi_1", "p1", 500)
	early.TxnDate = wStart.Add(-5 * 24 * time.Hour)
	look := &fakeLookups{ledgerBySrc: map[string][]LedgerRow{"pi_1": {early}}}
	in := Input{
		Charges: []Charge{charge("ch_1", "pi_1", 500), charge("ch_2", "pi_2", 700)},
		Donations: []CFDonation{{ID: "d1", InitiativeID: "p1", PaymentMethod: "stripe", Status: "succeeded",
			AmountCents: 500, StripeChargeID: "ch_1", StripePaymentIntentID: "pi_1", CreatedOn: inWin}},
	}
	fs, s := reconcile(t, in, look)
	wantTypes(t, fs, "missing_in_ledger:ch_2")
	if s.ChargesMatched != 1 {
		t.Fatalf("summary = %+v", s)
	}
}

func TestReconcile_InvoiceAliasDatedJustOutsideTheWindow(t *testing.T) {
	look := &fakeLookups{piForInvoice: map[string]string{"in_1": "pi_1"}}
	alias := row("t2", "in_1", "p", 200)
	alias.TxnDate = wEnd.Add(24 * time.Hour) // in the padded range
	unpaid := row("t3", "in_unpaid", "p", 50)
	unpaid.TxnDate = wStart.Add(-24 * time.Hour)
	in := Input{
		Charges:    []Charge{charge("ch_1", "pi_1", 200)},
		LedgerRows: []LedgerRow{row("t1", "ch_1", "p", 200), alias, unpaid},
	}
	fs, s := reconcile(t, in, look)
	// The alias is a duplicate; the unpaid invoice outside the window isn't reported as an orphan.
	wantTypes(t, fs, "duplicate_in_ledger:ch_1")
	if s.LedgerRowsChecked != 1 {
		t.Fatalf("ledger rows checked = %d, want 1 (only rows dated in the window)", s.LedgerRowsChecked)
	}
}

func TestReconcile_InvoiceLabelledAndOrphanedDonations(t *testing.T) {
	in := Input{
		Charges:    []Charge{charge("ch_inv", "pi_inv", 900), charge("ch_del", "pi_del", 300)},
		LedgerRows: []LedgerRow{row("t1", "ch_inv", "p1", 800), row("t2", "ch_del", "p_deleted", 300)},
		Donations: []CFDonation{
			// Invoice-labelled CF v2 donation: same checks as a card donation.
			{ID: "d1", InitiativeID: "p1", PaymentMethod: "invoice", Status: "succeeded", AmountCents: 900,
				StripeChargeID: "ch_inv", StripePaymentIntentID: "pi_inv", CreatedOn: inWin},
			// Initiative deleted (initiative_id SET NULL): no project mismatch.
			{ID: "d2", PaymentMethod: "stripe", Status: "succeeded", AmountCents: 300,
				StripeChargeID: "ch_del", StripePaymentIntentID: "pi_del", CreatedOn: inWin},
		},
	}
	fs, s := reconcile(t, in, nil)
	wantTypes(t, fs, "amount_mismatch:ch_inv", "cf_amount_mismatch:ch_inv")
	if s.DonationsChecked != 2 {
		t.Fatalf("donations checked = %d, want 2", s.DonationsChecked)
	}
}

func TestReconcile_EmptyIDsDontMatchEmptyLedgerKeys(t *testing.T) {
	// A Ledger row with an empty source_txn_id must not count as the row of a
	// charge without a payment intent, or of a donation with only one Stripe ID.
	look := &fakeLookups{piCharges: map[string]*Charge{"pi_d": {ID: "ch_d", PaymentIntentID: "pi_d", Status: "succeeded"}}}
	in := Input{
		Charges:    []Charge{charge("ch_1", "", 500)},
		LedgerRows: []LedgerRow{row("t0", "", "p1", 500)},
		Donations: []CFDonation{{ID: "d1", InitiativeID: "p1", PaymentMethod: "stripe", Status: "succeeded",
			AmountCents: 700, StripePaymentIntentID: "pi_d", CreatedOn: inWin}},
	}
	fs, s := reconcile(t, in, look)
	wantTypes(t, fs, "cf_missing_in_ledger:pi_d", "missing_in_ledger:ch_1")
	if s.ChargesMatched != 0 {
		t.Fatalf("summary = %+v", s)
	}
}

func TestReconcile_RetrySucceededAfterTheWindow(t *testing.T) {
	// Only the failed attempt is listed; the successful retry came after WindowEnd.
	failed := charge("ch_fail", "pi_x", 500)
	failed.Status = "failed"
	look := &fakeLookups{
		piCharges:    map[string]*Charge{"pi_x": {ID: "ch_ok", PaymentIntentID: "pi_x", Status: "succeeded"}},
		piForInvoice: map[string]string{"in_x": "pi_x"},
	}
	in := Input{
		Charges:    []Charge{failed},
		LedgerRows: []LedgerRow{row("t1", "pi_x", "p1", 500), row("t2", "in_x", "p2", 500)},
		Donations: []CFDonation{{ID: "d1", InitiativeID: "p1", PaymentMethod: "stripe", Status: "succeeded",
			AmountCents: 500, StripeChargeID: "ch_fail", StripePaymentIntentID: "pi_x", CreatedOn: inWin}},
	}
	fs, _ := reconcile(t, in, look)
	wantTypes(t, fs) // no orphan for pi_x or in_x, no cf_not_succeeded_in_stripe
}

func TestReconcile_LedgerLookupErrorFailsTheRun(t *testing.T) {
	look := &fakeLookups{err: errors.New("ledger down")}
	// Matched by nothing in the bulk list and no payment intent: only the Ledger lookup runs.
	in := Input{WindowStart: wStart, WindowEnd: wEnd, Now: wEnd, Charges: []Charge{charge("ch_1", "", 500)}}
	if _, _, err := Reconcile(context.Background(), in, look); err == nil {
		t.Fatal("expected an error when the Ledger lookup fails")
	}
}

func TestWindow(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	s, e, err := window(now, "", "")
	if err != nil || !e.Equal(now.Add(-2*time.Hour)) || !s.Equal(e.Add(-35*24*time.Hour)) {
		t.Fatalf("default window = %v..%v, %v", s, e, err)
	}
	s, e, err = window(now, "2026-11-01", "2026-12-01")
	if err != nil || s.Format(time.DateOnly) != "2026-11-01" || e.Format(time.DateOnly) != "2026-12-01" {
		t.Fatalf("explicit window = %v..%v, %v", s, e, err)
	}
	if s, _, _ = window(now, "2025-01-01", "2026-06-01"); s.Format(time.DateOnly) != cutover {
		t.Fatalf("start before the cutover = %v, want %s", s, cutover)
	}
	if _, e, _ = window(now, "", "2027-01-01"); !e.Equal(now.Add(-2 * time.Hour)) {
		t.Fatalf("future --to = %v, want capped at now-2h", e)
	}
	if _, _, err = window(now, "2026-12-01", "2026-11-01"); err == nil {
		t.Fatal("expected an error for an empty window")
	}
	if _, _, err = window(now, "11/01/2026", ""); err == nil {
		t.Fatal("expected an error for a bad date")
	}
}
