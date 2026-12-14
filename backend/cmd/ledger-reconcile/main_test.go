// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"testing"
	"time"
)

// Keys Datadog's JSON preprocessing reads as the log's own timestamp, status,
// host or service. slog's "time", "level" and "msg" are meant to be read that
// way; a finding field under any of these names rewrites the log instead.
var datadogReservedKeys = []string{
	"date", "timestamp", "@timestamp", "_timestamp", "Timestamp", "eventTime", "published_date",
	"status", "severity", "syslog.severity", "syslog.timestamp",
	"message", "log", "host", "hostname", "service",
}

func TestLogFinding_KeysDatadogLeavesAlone(t *testing.T) {
	full := Finding{
		Type: findingAmountMismatch, SourceTxnID: "ch_1", ProjectID: "init-1",
		StripeAmount: 500, LedgerAmount: 400, CFAmount: 500, LedgerTxnIDs: []string{"txn-1"},
		CFID: "cf-1", Date: inWin, Detail: "detail",
	}
	for _, tc := range []struct{ severity, level string }{
		{severityDiscrepancy, "WARN"},
		{severityNotice, "INFO"},
	} {
		var buf bytes.Buffer
		f := full
		f.Severity = tc.severity
		logFinding(slog.New(slog.NewJSONHandler(&buf, nil)), f)

		var line map[string]any
		if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
			t.Fatalf("%s: line is not JSON: %v\n%s", tc.severity, err, buf.String())
		}
		for _, k := range datadogReservedKeys {
			if _, ok := line[k]; ok {
				t.Errorf("%s: finding line has key %q, which Datadog reads as a log field", tc.severity, k)
			}
		}
		if line["level"] != tc.level || line["msg"] != "ledger reconcile finding" {
			t.Errorf("%s: level/msg = %v/%v, want %s/ledger reconcile finding", tc.severity, line["level"], line["msg"], tc.level)
		}
		if line["finding_severity"] != tc.severity || line["txn_date"] != inWin.Format(time.RFC3339) {
			t.Errorf("%s: finding_severity/txn_date = %v/%v", tc.severity, line["finding_severity"], line["txn_date"])
		}
	}
}
