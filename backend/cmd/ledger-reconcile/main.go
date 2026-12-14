// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// ledger-reconcile compares Stripe, the CF database and the Ledger service and
// reports what doesn't line up (lfx-crowdfunding#519). It only reads: nothing is
// repaired.
//
// Checks, for the window [now-35d, now-2h) by default:
//
//   - Stripe → Ledger: every succeeded charge has exactly one Ledger row under
//     its charge, payment intent or invoice ID, with the same amount. Refunded or
//     disputed charges are reported as notices (Ledger never records refunds).
//   - Ledger → Stripe: every Ledger row keyed by a Stripe ID belongs to a
//     succeeded charge (Finance's hand-posted rows are skipped).
//   - CF → Ledger: succeeded CF v2 card and invoice-labelled donations, offline donations and
//     returns/payouts have their Ledger row with the expected amount and project;
//     offline entries don't stay pending; card donations CF calls succeeded are
//     succeeded in Stripe.
//
// ID matching starts at the 2026-05-15 cutover: older Stripe rows in the Ledger are
// keyed by generated UUIDs ("reinstated from opensearch") and can't be matched.
//
// Output: one JSON log line per finding (msg "ledger reconcile finding", with
// finding_severity "discrepancy" or "notice") and one summary line (msg
// "ledger-reconcile complete"). The Datadog monitors in
// backend/docs/ledger-reconcile.md alert on the summary's discrepancy_count and
// on a missing summary.
//
// Usage:
//
//	go run ./cmd/ledger-reconcile [--from 2026-11-01] [--to 2026-12-01]
//
// Required env vars: DATABASE_URL, STRIPE_SECRET_KEY, LEDGER_BASE_URL, LEDGER_API_KEY.
//
// Exits 0 when the run completes, whatever it found; non-zero if it can't start
// or a source fails mid-run.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/infrastructure/clients"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/infrastructure/db"
)

const (
	defaultLookback = 35 * 24 * time.Hour
	// settleDelay leaves out the last two hours, so in-flight webhooks and Ledger
	// posts aren't reported as missing.
	settleDelay = 2 * time.Hour
	// ledgerPad widens the Ledger query so rows dated just outside the window
	// (txn_date vs charge created) still match.
	ledgerPad = 48 * time.Hour
	// cutover is the first day every Ledger Stripe row is keyed by a Stripe ID. Rows
	// dated up to 2026-05-14 were reinstated from OpenSearch under generated UUIDs
	// (#519 baseline) and can't be matched by ID.
	cutover = "2026-05-15"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	from := flag.String("from", "", "Window start, YYYY-MM-DD (UTC). Default: 35 days before --to")
	to := flag.String("to", "", "Window end (exclusive), YYYY-MM-DD (UTC). Default: now minus 2 hours")
	flag.Parse()

	start, end, err := window(time.Now().UTC(), *from, *to)
	if err != nil {
		logger.Error("ledger-reconcile: bad flags", "error", err)
		os.Exit(2)
	}
	if err := run(logger, start, end); err != nil {
		logger.Error("ledger-reconcile failed", "error", err)
		os.Exit(1)
	}
}

// window resolves the flags into [start, end). The start never goes before the cutover.
func window(now time.Time, from, to string) (time.Time, time.Time, error) {
	end := now.Add(-settleDelay)
	if to != "" {
		t, err := time.Parse(time.DateOnly, to)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("--to: %w", err)
		}
		if t.After(end) {
			t = end
		}
		end = t
	}
	start := end.Add(-defaultLookback)
	if from != "" {
		t, err := time.Parse(time.DateOnly, from)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("--from: %w", err)
		}
		start = t
	}
	floor, _ := time.Parse(time.DateOnly, cutover)
	if start.Before(floor) {
		start = floor
	}
	if !start.Before(end) {
		return time.Time{}, time.Time{}, errors.New("window is empty: --from must be before --to")
	}
	return start, end, nil
}

func run(logger *slog.Logger, start, end time.Time) error {
	ctx := context.Background()
	began := time.Now()

	cfg, err := loadConfig()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	pool, err := db.NewPool(ctx, db.PoolConfig{DSN: cfg.DatabaseURL, MaxConns: 2, MinConns: 1, ConnMaxLifetime: 5 * time.Minute})
	if err != nil {
		return fmt.Errorf("database pool: %w", err)
	}
	defer pool.Close()

	ledgerClient, ok := clients.NewLedgerClient(clients.LedgerConfig{
		BaseURL: cfg.LedgerBaseURL, APIKey: cfg.LedgerAPIKey, Timeout: 30 * time.Second,
	}).(ledgerAPI)
	if !ok {
		return errors.New("ledger client does not support offline lookups")
	}
	st := stripeSource{api: stripe.NewClient(cfg.StripeSecretKey)}
	lg := ledgerSource{api: ledgerClient}
	cf := cfStore{pool: pool}

	logger.Info("ledger-reconcile starting", "window_start", start, "window_end", end)
	in := Input{WindowStart: start, WindowEnd: end, Now: time.Now().UTC()}
	if in.Charges, err = st.ListCharges(ctx, start, end); err != nil {
		return err
	}
	if in.LedgerRows, err = lg.ListStripeRows(ctx, start.Add(-ledgerPad), end.Add(ledgerPad)); err != nil {
		return err
	}
	if in.Donations, err = cf.Donations(ctx, start, end); err != nil {
		return err
	}
	if in.Adjustments, err = cf.Adjustments(ctx, start, end); err != nil {
		return err
	}

	findings, sum, err := Reconcile(ctx, in, lookups{stripeSource: st, ledgerSource: lg})
	if err != nil {
		return fmt.Errorf("reconcile: %w", err)
	}
	for _, f := range findings {
		logFinding(logger, f)
	}
	logger.Info("ledger-reconcile complete",
		"window_start", start, "window_end", end, "duration", time.Since(began).String(),
		"charges_checked", sum.ChargesChecked, "charges_matched", sum.ChargesMatched,
		"ledger_rows_checked", sum.LedgerRowsChecked,
		"donations_checked", sum.DonationsChecked, "adjustments_checked", sum.AdjustmentsChecked,
		"discrepancy_count", sum.Discrepancies, "notice_count", sum.Notices, "by_type", sum.ByType,
	)
	return nil
}

// logFinding writes one finding. No donor names or emails: IDs, amounts and dates only.
//
// Keys must not be ones Datadog reads as the log's own status or timestamp. A
// "severity" key replaced the WARN status (status:debug), and a "date" key filed
// the line at the transaction's date instead of the run's.
func logFinding(logger *slog.Logger, f Finding) {
	attrs := []any{
		"finding_type", f.Type, "finding_severity", f.Severity, "source_txn_id", f.SourceTxnID,
		"txn_date", f.Date.Format(time.RFC3339),
	}
	if f.ProjectID != "" {
		attrs = append(attrs, "initiative_id", f.ProjectID)
	}
	if f.StripeAmount != 0 {
		attrs = append(attrs, "stripe_amount_cents", f.StripeAmount)
	}
	if f.LedgerAmount != 0 {
		attrs = append(attrs, "ledger_amount_cents", f.LedgerAmount)
	}
	if f.CFAmount != 0 {
		attrs = append(attrs, "cf_amount_cents", f.CFAmount)
	}
	if len(f.LedgerTxnIDs) > 0 {
		attrs = append(attrs, "ledger_txn_ids", f.LedgerTxnIDs)
	}
	if f.CFID != "" {
		attrs = append(attrs, "cf_id", f.CFID)
	}
	if f.Detail != "" {
		attrs = append(attrs, "detail", f.Detail)
	}
	if f.Severity == severityDiscrepancy {
		logger.Warn("ledger reconcile finding", attrs...)
		return
	}
	logger.Info("ledger reconcile finding", attrs...)
}

type config struct {
	DatabaseURL     string
	StripeSecretKey string
	LedgerBaseURL   string
	LedgerAPIKey    string
}

func loadConfig() (*config, error) {
	cfg := &config{
		DatabaseURL:     os.Getenv("DATABASE_URL"),
		StripeSecretKey: os.Getenv("STRIPE_SECRET_KEY"),
		LedgerBaseURL:   os.Getenv("LEDGER_BASE_URL"),
		LedgerAPIKey:    os.Getenv("LEDGER_API_KEY"),
	}
	for _, kv := range []struct{ name, v string }{
		{"DATABASE_URL", cfg.DatabaseURL}, {"STRIPE_SECRET_KEY", cfg.StripeSecretKey},
		{"LEDGER_BASE_URL", cfg.LedgerBaseURL}, {"LEDGER_API_KEY", cfg.LedgerAPIKey},
	} {
		if kv.v == "" {
			return nil, fmt.Errorf("%s is required", kv.name)
		}
	}
	return cfg, nil
}
