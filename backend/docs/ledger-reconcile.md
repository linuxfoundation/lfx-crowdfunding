# ledger-reconcile

Daily read-only check that Stripe, the CF database and the Ledger service agree
(lfx-crowdfunding#519). It reports problems and doesn't fix anything.

- Code: `backend/cmd/ledger-reconcile/`
- CronJob: `charts/lfx-crowdfunding-backend/templates/cronjob-ledger-reconcile.yaml`, `ledgerReconcileCronJob` in `values.yaml` (off by default, daily 06:30 UTC)
- Triage: Efren Lim, alerts in `#lfx-crowdfunding-alerts`

## What it checks

By default the window is `[now - 35 days, now - 2 hours)`. The last two hours are left out so
webhooks and Ledger posts still in flight aren't reported.

| Check | Finding | Severity |
| --- | --- | --- |
| Every succeeded Stripe charge has a Ledger row under its charge, payment intent or invoice ID (IDs not in the bulk list are looked up in the Ledger at any date before the charge counts as missing) | `missing_in_ledger` | discrepancy |
| ... with the same amount | `amount_mismatch` | discrepancy |
| ... and only one row (invoice aliases dated up to 48h outside the window included) | `duplicate_in_ledger` | discrepancy |
| Refunded or disputed charges (the Ledger never records refunds) | `refunded_or_disputed` | notice |
| Every Ledger `stripe` row keyed by a Stripe ID belongs to a succeeded charge | `orphan_in_ledger` | discrepancy |
| Succeeded CF v2 card and invoice-labelled donations (those with a Stripe ID), offline donations and returns/payouts have their Ledger row | `cf_missing_in_ledger` | discrepancy |
| ... with the expected amount (returns and payouts are negative in the Ledger) | `cf_amount_mismatch` | discrepancy |
| ... on the same initiative (skipped when the initiative was deleted) | `cf_project_mismatch` | discrepancy |
| A CF card donation marked succeeded is succeeded in Stripe | `cf_not_succeeded_in_stripe` | discrepancy |
| Offline donations and adjustments don't stay `pending` for more than an hour | `cf_stuck_pending` | discrepancy |

Out of scope for now:

- **Before 2026-05-15:** older Ledger Stripe rows are keyed by generated UUIDs ("missing transaction
  reinstated from opensearch") and can't be matched by ID. `--from` never goes earlier than this date.
- **Expensify:** the scheduled sync doesn't post (ledger-service#320).
- **Finance's hand-posted rows:** `user_id = auth0|communitybridge` rows aren't compared with Stripe.

## Output

Every line is JSON on stdout, under Datadog service `lfx-crowdfunding-backend` and pod
component `ledger-reconcile`:

- One `ledger reconcile finding` line per finding, with `finding_type`, `finding_severity`,
  `source_txn_id`, `initiative_id`, the amounts (`stripe_amount_cents`, `ledger_amount_cents`,
  `cf_amount_cents`), `ledger_txn_ids`, `cf_id`, `txn_date` and `detail`. Discrepancies log at
  WARN, notices at INFO. Lines carry no names or emails.
- One `ledger-reconcile complete` summary line with the window, counts per check,
  `discrepancy_count`, `notice_count` and `by_type`.

Don't name a finding field `severity`, `status`, `date` or `timestamp`. Datadog reads those keys
as the log's own status and timestamp: `severity: discrepancy` turned the WARN line into
`status:debug`, and `date` filed the line at the transaction's date, where lines dated more than
about 18 hours back aren't indexed at all. `TestLogFinding_KeysDatadogLeavesAlone` guards this.

The job exits 0 whenever the run completes, whatever it finds. It exits non-zero only when it can't
start or a source (Stripe, Ledger, DB) fails mid-run, so a failed run never looks like an all-clear.

## Datadog monitors

Both monitors notify `@slack-lfx-crowdfunding-alerts`. Check that the Slack integration includes the
channel first.

Both read the summary line, which is logged once per run at run time. They filter on
`kube_app_component:ledger-reconcile`, not `kube_cronjob`: a manual run is tagged
`kube_cronjob:ledger-reconcile-manual`, so a filter on the CronJob's name misses it. Env tags are
`env:production`, `env:staging` and `env:development`. The message is matched as plain text (there
is no `@msg` attribute).

1. **Discrepancies found** (log alert):
   - query: `logs("env:production service:lfx-crowdfunding-backend kube_app_component:ledger-reconcile \"ledger-reconcile complete\" @discrepancy_count:>0").index("*").rollup("count").last("1d") > 0`
   - message: point to this page. The summary's `by_type` has the count per finding type
     (`@by_type.cf_stuck_pending:1`).
   - The findings themselves: `env:production service:lfx-crowdfunding-backend kube_app_component:ledger-reconcile "ledger reconcile finding" @finding_severity:discrepancy`
2. **No run** (log alert):
   - query: `logs("env:production service:lfx-crowdfunding-backend kube_app_component:ledger-reconcile \"ledger-reconcile complete\"").index("*").rollup("count").last("26h") < 1`
   - This fires when the job didn't run, or failed before finishing.

## Running it by hand

In the cluster:

```sh
kubectl create job --from=cronjob/lfx-crowdfunding-backend-ledger-reconcile ledger-reconcile-manual-$(date +%s) -n crowdfunding-backend
```

From a laptop: `DATABASE_URL` (read-only session recommended), `STRIPE_SECRET_KEY`,
`LEDGER_BASE_URL` and `LEDGER_API_KEY`, then:

```sh
go run ./cmd/ledger-reconcile --from 2026-11-01 --to 2026-12-01
```

## Triage

| Finding | Usual cause | Fix |
| --- | --- | --- |
| `missing_in_ledger`, legacy charge | Ledger's Stripe webhook missed or dropped the charge (for example missing user/project attribution) | Post the row with `POST /transactions?version=v2`, copying the subscription's other months (see the handbook's 2026-12-09 renewals repair) |
| `missing_in_ledger` / `cf_missing_in_ledger`, CF v2 one-time | CF's Ledger post failed; Stripe's retry doesn't post again | Post the row; check crowdfunding-backend logs for `failed to post transaction to ledger` |
| `duplicate_in_ledger` | The same payment is recorded under two IDs (for example invoice and charge) | Delete the extra row with a guarded script |
| `orphan_in_ledger` | A Ledger row for a charge that failed or doesn't exist | Check Stripe; delete or correct the row |
| `cf_stuck_pending` | An offline entry's Ledger post never confirmed | Re-submit it from the UI (idempotent), or check the Ledger |
| `refunded_or_disputed` | Refund or dispute in Stripe | Finance adjusts by hand if needed |
