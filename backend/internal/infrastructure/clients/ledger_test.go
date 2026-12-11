// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package clients

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain"
)

func TestLedgerGetTransactions_MapsProjectIDToLedgerProjectID(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/transactions" {
			t.Fatalf("path = %q, want /transactions", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"totalTransactionCount": 1,
			"transactionsPerPage": 10,
			"currentPage": 1,
			"hasNext": false,
			"transactions": [{
				"txnID": "txn-1",
				"projectID": "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa",
				"userID": "auth0|user1",
				"organizationID": "",
				"accountEmail": "",
				"submitterName": "Alice",
				"txnType": "credit",
				"txnCategory": "Mentorship",
				"amount": 100,
				"txnDate": 1735689600,
				"subscriptionID": ""
			}]
		}`))
	}))
	defer srv.Close()

	client := NewLedgerClient(LedgerConfig{BaseURL: srv.URL, APIKey: "test", Timeout: 2 * time.Second})
	list, err := client.GetTransactions(context.Background(), TransactionFilter{ProjectID: "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", Limit: 10, Offset: 0})
	if err != nil {
		t.Fatalf("GetTransactions error: %v", err)
	}
	if len(list.Data) != 1 {
		t.Fatalf("len(Data) = %d, want 1", len(list.Data))
	}
	if list.Data[0].LedgerProjectID != "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa" {
		t.Errorf("LedgerProjectID = %q, want mapped projectID", list.Data[0].LedgerProjectID)
	}
}

func TestLedgerGetTransactions_NameOnlyOrgIsOrganizationDonor(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"transactions": [{
			"txnID": "txn-1",
			"userID": "auth0|user1",
			"organizationName": "Acme Inc.",
			"organizationDomain": "acme.com",
			"txnType": "credit",
			"amount": 100
		}]}`))
	}))
	defer srv.Close()

	client := NewLedgerClient(LedgerConfig{BaseURL: srv.URL, APIKey: "test", Timeout: 2 * time.Second})
	list, err := client.GetTransactions(context.Background(), TransactionFilter{ProjectID: "p", Limit: 10})
	if err != nil {
		t.Fatalf("GetTransactions error: %v", err)
	}
	got := list.Data[0]
	if got.DonorType != "organization" || got.LedgerOrgName != "Acme Inc." || got.LedgerOrgDomain != "acme.com" {
		t.Errorf("got DonorType=%q LedgerOrgName=%q LedgerOrgDomain=%q, want organization/Acme Inc./acme.com",
			got.DonorType, got.LedgerOrgName, got.LedgerOrgDomain)
	}
}

func TestLedgerGetOrgDonationTotals_SendsKeysAndDecodes(t *testing.T) {
	t.Parallel()

	var gotKeys string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKeys = r.URL.Query().Get("keys")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"orgId": "cncf.io", "amount_in_cents": 500}, {"orgId": "c64448e2", "amount_in_cents": 200}]`))
	}))
	defer srv.Close()

	client := NewLedgerClient(LedgerConfig{BaseURL: srv.URL, APIKey: "test", Timeout: 2 * time.Second})
	totals, err := client.GetOrgDonationTotals(context.Background(), []string{"cncf.io", "c64448e2"})
	if err != nil {
		t.Fatalf("GetOrgDonationTotals error: %v", err)
	}
	if gotKeys != "cncf.io,c64448e2" {
		t.Errorf("keys query: got %q", gotKeys)
	}
	if totals["cncf.io"] != 500 || totals["c64448e2"] != 200 {
		t.Errorf("totals: got %v", totals)
	}
}

func TestLedgerGetUserBalance_EscapesUserIDAndDecodes(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.EscapedPath(); got != "/balance/user/auth0%7Cabc" {
			t.Errorf("path = %q, want /balance/user/auth0%%7Cabc", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"userID":"auth0|abc","totalCredit":125000,"projectsSupported":3}`))
	}))
	defer srv.Close()

	client := NewLedgerClient(LedgerConfig{BaseURL: srv.URL, APIKey: "test", Timeout: 2 * time.Second})
	b, err := client.GetUserBalance(context.Background(), "auth0|abc")
	if err != nil {
		t.Fatalf("GetUserBalance error: %v", err)
	}
	if b.TotalCreditCents != 125000 || b.ProjectsSupported != 3 {
		t.Errorf("got %+v, want totalCredit 125000, projectsSupported 3", b)
	}
}

func TestLedgerGetUserBalance_UpstreamError(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	client := NewLedgerClient(LedgerConfig{BaseURL: srv.URL, APIKey: "test", Timeout: 2 * time.Second})
	if _, err := client.GetUserBalance(context.Background(), "auth0|abc"); !errors.Is(err, domain.ErrUpstreamUnavailable) {
		t.Fatalf("err = %v, want ErrUpstreamUnavailable", err)
	}
}

func TestLedgerGetUserBalance_TransportError(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.Close()

	client := NewLedgerClient(LedgerConfig{BaseURL: srv.URL, APIKey: "test", Timeout: 2 * time.Second})
	if _, err := client.GetUserBalance(context.Background(), "auth0|abc"); !errors.Is(err, domain.ErrUpstreamUnavailable) {
		t.Fatalf("err = %v, want ErrUpstreamUnavailable", err)
	}
}

func TestLedgerFindOfflineTransaction_PagesOfflineCreditsForTheReference(t *testing.T) {
	t.Parallel()

	var pages []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("projectID") != "init-1" || q.Get("txnType") != "credit" || q.Get("userID") != "auth0|communitybridge" || q.Get("perPage") != "100" {
			t.Errorf("query = %v", q)
		}
		pages = append(pages, q.Get("page"))
		w.Header().Set("Content-Type", "application/json")
		rows := make([]string, 0, 100)
		ref := "OTHER-REF"
		if q.Get("page") == "2" {
			ref = "TEST-REF-001"
		}
		for i := 0; i < 100; i++ {
			rows = append(rows, `{"projectID":"init-1","sourceTxnID":"`+ref+`","amount":100000,"organizationDomain":"example.com","txnType":"credit"}`)
		}
		_, _ = w.Write([]byte(`{"totalTransactionCount": 250, "transactions": [` + strings.Join(rows, ",") + `]}`))
	}))
	defer srv.Close()

	client := NewLedgerClient(LedgerConfig{BaseURL: srv.URL, APIKey: "test", Timeout: 2 * time.Second}).(*ledgerHTTPClient)
	txn, err := client.FindOfflineTransaction(context.Background(), "init-1", "TEST-REF-001")
	if err != nil {
		t.Fatalf("FindOfflineTransaction: %v", err)
	}
	if txn == nil || txn.AmountCents != 100000 || txn.LedgerOrgDomain != "example.com" || txn.LedgerProjectID != "init-1" {
		t.Fatalf("txn = %+v", txn)
	}
	if strings.Join(pages, ",") != "1,2" {
		t.Errorf("pages = %v, want 1,2", pages)
	}

	pages = nil
	missing, err := client.FindOfflineTransaction(context.Background(), "init-1", "TEST-REF-404")
	if err != nil || missing != nil {
		t.Fatalf("missing ref: txn=%+v err=%v, want nil, nil", missing, err)
	}
	if strings.Join(pages, ",") != "1,2,3" {
		t.Errorf("pages = %v, want 1,2,3 (stops at the total)", pages)
	}
}

// Outgoing rows (#489): a debit's org doesn't make it an org row, a negative
// credit is a return, and only LF's manual rows carry their comment.
func TestLedgerGetTransactions_OutgoingRows(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("txnType"); got != "outgoing" {
			t.Errorf("txnType = %q, want outgoing", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"transactions": [
			{"txnID": "payout", "userID": "auth0|communitybridge", "sourceAccountID": "manual_from_lf",
			 "organizationName": "CNCF", "organizationDomain": "cncf.io", "submitterName": "Jane Payee",
			 "txnType": "debit", "amount": -1000000, "txnComment": " Rewards payout "},
			{"txnID": "return", "userID": "auth0|communitybridge", "sourceAccountID": "manual_from_lf",
			 "organizationName": "CNCF", "organizationDomain": "cncf.io",
			 "txnType": "credit", "amount": -150000, "txnComment": "Mentee failed"},
			{"txnID": "expensify", "userID": "auth0|someone", "sourceAccountID": "expensify-account",
			 "submitterName": "Someone", "txnType": "debit", "amount": -5000, "txnComment": "private note"}
		]}`))
	}))
	defer srv.Close()

	client := NewLedgerClient(LedgerConfig{BaseURL: srv.URL, APIKey: "test", Timeout: 2 * time.Second})
	list, err := client.GetTransactions(context.Background(), TransactionFilter{ProjectID: "p", TxnType: "outgoing", Limit: 10})
	if err != nil {
		t.Fatalf("GetTransactions error: %v", err)
	}
	payout, ret, expensify := list.Data[0], list.Data[1], list.Data[2]
	if payout.Type != "reimbursement" || payout.DonorType != "individual" || payout.DonorName != "Jane Payee" || payout.Comment != "Rewards payout" {
		t.Errorf("payout = %+v", payout)
	}
	if ret.Type != "return" || ret.DonorType != "organization" || ret.Comment != "Mentee failed" {
		t.Errorf("return = %+v", ret)
	}
	if expensify.Comment != "" {
		t.Errorf("expensify comment = %q, want it kept private", expensify.Comment)
	}
}

func TestLedgerFindOfflineAdjustment_PagesAllTypes(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Has("txnType") || q.Get("userID") != "auth0|communitybridge" {
			t.Errorf("query = %v, want no txnType and the offline userID", q)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"totalTransactionCount": 1, "transactions": [
			{"projectID": "init-1", "sourceTxnID": "TEST-RETURN", "txnType": "credit", "amount": -150000, "organizationDomain": "cncf.io"}
		]}`))
	}))
	defer srv.Close()

	client := NewLedgerClient(LedgerConfig{BaseURL: srv.URL, APIKey: "test", Timeout: 2 * time.Second}).(*ledgerHTTPClient)
	txn, err := client.FindOfflineAdjustment(context.Background(), "init-1", "TEST-RETURN")
	if err != nil {
		t.Fatalf("FindOfflineAdjustment: %v", err)
	}
	if txn == nil || txn.Type != "return" || txn.AmountCents != -150000 {
		t.Fatalf("txn = %+v", txn)
	}
}

func TestLedgerGetTransactions_SourceTypeAndDateRange(t *testing.T) {
	t.Parallel()

	var got url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"transactions": []}`))
	}))
	defer srv.Close()

	client := NewLedgerClient(LedgerConfig{BaseURL: srv.URL, APIKey: "test", Timeout: 2 * time.Second})
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if _, err := client.GetTransactions(context.Background(), TransactionFilter{
		SourceType: "stripe", SourceTxnID: "pi_1", StartDate: start, EndDate: end, Limit: 100,
	}); err != nil {
		t.Fatalf("GetTransactions error: %v", err)
	}
	if got.Get("sourceType") != "stripe" {
		t.Errorf("sourceType = %q, want stripe", got.Get("sourceType"))
	}
	if got.Get("sourceTxnID") != "pi_1" {
		t.Errorf("sourceTxnID = %q, want pi_1", got.Get("sourceTxnID"))
	}
	if got.Get("startDate") != "1793491200" || got.Get("endDate") != "1796083200" {
		t.Errorf("startDate/endDate = %q/%q, want 1793491200/1796083200", got.Get("startDate"), got.Get("endDate"))
	}

	// Without them the request is unchanged: all-time, no upper bound, no source filter.
	if _, err := client.GetTransactions(context.Background(), TransactionFilter{ProjectID: "p"}); err != nil {
		t.Fatalf("GetTransactions error: %v", err)
	}
	if got.Get("startDate") != "0" || got.Has("endDate") || got.Has("sourceType") {
		t.Errorf("default query = %v, want startDate=0 and no endDate/sourceType", got)
	}
}
