// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package handler provides HTTP handlers for the initiatives API.
package handler

import (
	"crypto/md5" //nolint:gosec // MD5 used for non-cryptographic ETag generation only
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"unicode"

	"github.com/go-chi/chi/v5"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain/models"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/service"
)

var uuidPattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

const (
	maxTransactionPageSize     = 100
	defaultTransactionPageSize = 10
)

var categoryTypeAllowedRune = regexp.MustCompile(`^[\p{L}\p{N} _\-./&()']+$`)

// InitiativeHandler holds Chi handlers for the /crowdfunding/initiatives resource.
type InitiativeHandler struct {
	svc              *service.InitiativeService
	allowedApprovers []string
	logger           *slog.Logger
}

// NewInitiativeHandler creates an InitiativeHandler.
// allowedApprovers is the list of usernames permitted to approve or decline
// initiatives (sourced from the ALLOWED_APPROVERS env var).
func NewInitiativeHandler(svc *service.InitiativeService, allowedApprovers []string, logger *slog.Logger) *InitiativeHandler {
	return &InitiativeHandler{svc: svc, allowedApprovers: allowedApprovers, logger: logger}
}

// List handles GET /crowdfunding/initiatives — public, unauthenticated.
// Only published initiatives are listed; any status or owner_id query
// parameter is ignored. Owners list their own initiatives in any status via
// GET /crowdfunding/me/initiatives.
func (h *InitiativeHandler) List(w http.ResponseWriter, r *http.Request) {
	limit, offset, ok := parsePaginationParams(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()

	filter := models.InitiativeFilter{
		InitiativeType: q.Get("type"),
		Status:         models.StatusPublished,
		Search:         q.Get("search"),
		SortBy:         strings.ToLower(q.Get("sort_by")),
		SortDir:        strings.ToLower(q.Get("sort_dir")),
		Limit:          limit,
		Offset:         offset,
	}
	initiatives, meta, err := h.svc.List(r.Context(), filter)
	if err != nil {
		Error(w, err)
		return
	}
	if initiatives == nil {
		initiatives = []*models.Initiative{}
	}
	JSON(w, http.StatusOK, map[string]any{
		"data": initiatives,
		"meta": meta,
	})
}

// ListForUser handles GET /crowdfunding/me/initiatives — requires JWT with access:me scope.
// Returns initiatives owned by the authenticated caller, paginated.
func (h *InitiativeHandler) ListForUser(w http.ResponseWriter, r *http.Request) {
	principal := auth.PrincipalFromContext(r.Context())
	if principal == nil || principal.Username == "" {
		Error(w, domain.ErrUnauthorized)
		return
	}

	limit, offset, ok := parsePaginationParams(w, r)
	if !ok {
		return
	}

	statuses, ok := parseStatusFilter(w, r)
	if !ok {
		return
	}

	initiatives, meta, err := h.svc.ListForUser(r.Context(), principal.Username, models.InitiativeFilter{
		Statuses: statuses,
		Limit:    limit,
		Offset:   offset,
	})
	if err != nil {
		Error(w, err)
		return
	}
	if initiatives == nil {
		initiatives = []*models.Initiative{}
	}
	JSON(w, http.StatusOK, map[string]any{
		"data": initiatives,
		"meta": meta,
	})
}

// ListByAttribution returns a handler for GET /crowdfunding/{organizations|projects}/{uid}/initiatives:
// every initiative (any status) attributed to that entity, for the Org/Project
// lens pages, including unpublished ones. Access is enforced only at the
// gateway: Heimdall always runs openfga_check on the parent (writer on b2b_org,
// writer_guard on project), with no allow_all fallback. Per the platform rule
// the gateway JWT is the authorization, so there is no service-side re-check.
func (h *InitiativeHandler) ListByAttribution(t models.AttributionType) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		attr := models.Attribution{Type: t, EntityUID: chi.URLParam(r, "uid")}
		if err := attr.Validate(); err != nil {
			Error(w, fmt.Errorf("%w: %v", domain.ErrInvalidInput, err))
			return
		}
		limit, offset, ok := parsePaginationParams(w, r)
		if !ok {
			return
		}
		statuses, ok := parseStatusFilter(w, r)
		if !ok {
			return
		}
		initiatives, meta, err := h.svc.ListByAttribution(r.Context(), models.InitiativeFilter{
			AttributedToType: attr.Type,
			AttributedToUID:  attr.EntityUID,
			Statuses:         statuses,
			Limit:            limit,
			Offset:           offset,
		})
		if err != nil {
			Error(w, err)
			return
		}
		if initiatives == nil {
			initiatives = []*models.Initiative{}
		}
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("Vary", "Authorization")
		JSON(w, http.StatusOK, map[string]any{"data": initiatives, "meta": meta})
	}
}

// GetByID handles GET /crowdfunding/initiatives/{id} — accepts a slug or UUID.
// Slugs are the canonical public identifier; UUIDs are supported as a fallback.
// Only published initiatives are returned to anonymous callers; approvers may
// retrieve initiatives in any status (e.g. "submitted") for review purposes.
// Beneficiaries, contributors, mentors and contacts are never included: they
// hold third-party contact details (emails, phone numbers) and this response
// is publicly cacheable. Managers read them via GET /crowdfunding/initiatives/{id}/manage.
func (h *InitiativeHandler) GetByID(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var (
		initiative *models.Initiative
		err        error
	)
	if uuidPattern.MatchString(id) {
		initiative, err = h.svc.GetByID(r.Context(), id)
	} else {
		initiative, err = h.svc.GetBySlug(r.Context(), id)
	}
	if err != nil {
		Error(w, err)
		return
	}
	cacheControl := "public, max-age=60, stale-while-revalidate=300"
	if !initiative.Status.EqualFold(models.StatusPublished) {
		// Non-published initiatives are visible to approvers only.
		principal := auth.PrincipalFromContext(r.Context())
		if !h.isApprover(principal) {
			Error(w, domain.ErrInitiativeNotFound)
			return
		}
		// Approver-only response: shared caches must not store it.
		cacheControl = "private, no-store"
		w.Header().Set("Vary", "Authorization")
	}

	initiative.Beneficiaries = nil
	initiative.Contributors = nil
	initiative.Mentors = nil
	initiative.Contacts = nil

	body, err := json.Marshal(initiative)
	if err != nil {
		Error(w, err)
		return
	}
	etag := etagOf(body)
	w.Header().Set("Cache-Control", cacheControl)
	w.Header().Set("ETag", etag)
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// GetForUser handles GET /crowdfunding/initiatives/{id}/manage — requires JWT
// with access:me scope.
// Accepts a slug or UUID. Returns the initiative in any status, with contacts, to
// callers who can manage it (creator or a writer on its attributed entity), so they
// can open drafts the public detail endpoint hides. Others get 404 (not 403) to
// avoid leaking its existence.
func (h *InitiativeHandler) GetForUser(w http.ResponseWriter, r *http.Request) {
	// Caller-dependent and carries contact details: never shared-cacheable,
	// including the 401/404 below.
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Vary", "Authorization")
	principal := auth.PrincipalFromContext(r.Context())
	if principal == nil || principal.Username == "" {
		Error(w, domain.ErrUnauthorized)
		return
	}

	id := chi.URLParam(r, "id")
	initiative, err := h.svc.GetForUser(r.Context(), id, principal.Username)
	if err != nil {
		Error(w, err)
		return
	}

	JSON(w, http.StatusOK, initiative)
}

// ResolveSlugToUID handles GET /crowdfunding/initiatives/slug-to-uid/{slug} — requires
// a valid JWT (any scope). Service-to-service: the Self Serve BFF calls it to
// resolve a route slug before the UUID-only /manage reads (a 404 here is its
// not-found signal), Ledger calls it with an M2M token, and lfx-v2-helm's
// crowdfunding_slug_resolver_contextualizer calls it from Heimdall pipelines.
// Not meant for browsers. Resolves regardless of initiative status, mirroring
// lfx-v2-project-service's slug-to-uid endpoint.
func (h *InitiativeHandler) ResolveSlugToUID(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	id, err := h.svc.ResolveSlug(r.Context(), slug)
	if err != nil {
		Error(w, err)
		return
	}
	JSON(w, http.StatusOK, map[string]string{"uid": id})
}

// Create handles POST /crowdfunding/initiatives — requires JWT.
func (h *InitiativeHandler) Create(w http.ResponseWriter, r *http.Request) {
	principal := auth.PrincipalFromContext(r.Context())
	if principal == nil || principal.Username == "" {
		Error(w, domain.ErrUnauthorized)
		return
	}

	var input models.InitiativeCreateInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		Error(w, domain.ErrInvalidInput)
		return
	}

	created, err := h.svc.Create(r.Context(), principal.Username, input)
	if err != nil {
		Error(w, err)
		return
	}
	JSON(w, http.StatusCreated, created)
}

// Update handles PATCH /crowdfunding/initiatives/{id} — requires JWT.
func (h *InitiativeHandler) Update(w http.ResponseWriter, r *http.Request) {
	principal := auth.PrincipalFromContext(r.Context())
	if principal == nil || principal.Username == "" {
		Error(w, domain.ErrUnauthorized)
		return
	}

	id := chi.URLParam(r, "id")
	var input models.InitiativeUpdateInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		Error(w, domain.ErrInvalidInput)
		return
	}

	updated, err := h.svc.Update(r.Context(), id, principal.Username, input)
	if err != nil {
		Error(w, err)
		return
	}
	JSON(w, http.StatusOK, updated)
}

// UpdateAttribution handles PUT /crowdfunding/initiatives/{id}/attribution —
// requires JWT. The body is the new attribution. Creator-only, while submitted.
func (h *InitiativeHandler) UpdateAttribution(w http.ResponseWriter, r *http.Request) {
	principal := auth.PrincipalFromContext(r.Context())
	if principal == nil || principal.Username == "" {
		Error(w, domain.ErrUnauthorized)
		return
	}

	id := chi.URLParam(r, "id")
	var input models.Attribution
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		Error(w, domain.ErrInvalidInput)
		return
	}

	updated, err := h.svc.UpdateAttribution(r.Context(), id, principal.Username, input)
	if err != nil {
		Error(w, err)
		return
	}
	JSON(w, http.StatusOK, updated)
}

// GetTransactions handles GET /crowdfunding/initiatives/{id}/transactions
// Accepts ?type=donations|expenses&limit=N&offset=N.
// Resolves the initiative by slug or UUID, verifies it is published, then calls Ledger.
func (h *InitiativeHandler) GetTransactions(w http.ResponseWriter, r *http.Request) {
	value := chi.URLParam(r, "id")

	initiativeID, err := h.resolvePublishedInitiativeID(r, value)
	if err != nil {
		Error(w, err)
		return
	}

	// Public, published-only data — safe for shared caches.
	h.writeTransactions(w, r, initiativeID, "public, max-age=60, stale-while-revalidate=300")
}

// resolvePublishedInitiativeID resolves a slug or UUID to the initiative's UUID,
// verifying it exists and is published. Uses lightweight lookups (no Ledger
// enrichment) since transactions come from Ledger directly.
func (h *InitiativeHandler) resolvePublishedInitiativeID(r *http.Request, value string) (string, error) {
	if uuidPattern.MatchString(value) {
		if err := h.svc.CheckPublishedByID(r.Context(), value); err != nil {
			return "", err
		}
		return value, nil
	}
	return h.svc.GetIDBySlug(r.Context(), value)
}

// GetMyTransactions handles GET /crowdfunding/me/initiatives/{id}/my-transactions — requires JWT.
// Returns transactions on the given published initiative that belong to the authenticated
// caller, identified by their Ledger user ID (users.legacy_user_id, falling back to the JWT subject).
func (h *InitiativeHandler) GetMyTransactions(w http.ResponseWriter, r *http.Request) {
	principal := auth.PrincipalFromContext(r.Context())
	if principal == nil || principal.UserID == "" {
		Error(w, domain.ErrUnauthorized)
		return
	}

	value := chi.URLParam(r, "id")
	var initiativeID string
	if uuidPattern.MatchString(value) {
		if err := h.svc.CheckPublishedByID(r.Context(), value); err != nil {
			Error(w, err)
			return
		}
		initiativeID = value
	} else {
		id, err := h.svc.GetIDBySlug(r.Context(), value)
		if err != nil {
			Error(w, err)
			return
		}
		initiativeID = id
	}

	txnTypeParam := strings.ToLower(r.URL.Query().Get("type"))
	var ledgerTxnType string
	switch txnTypeParam {
	case models.TransactionQueryTypeDonations:
		ledgerTxnType = models.TransactionTypeDonation
	case models.TransactionQueryTypeExpenses:
		ledgerTxnType = models.TransactionTypeReimbursement
	}

	limit, offset, ok := parsePaginationParams(w, r)
	if !ok {
		return
	}
	if limit <= 0 {
		limit = defaultTransactionPageSize
	} else if limit > maxTransactionPageSize {
		limit = maxTransactionPageSize
	}
	if offset < 0 {
		offset = 0
	}

	subscriptionOnly := r.URL.Query().Get("subscriptionOnly") == "true"

	list, err := h.svc.GetMyTransactions(r.Context(), initiativeID, h.svc.LedgerUserID(r.Context(), principal.Username, principal.UserID), ledgerTxnType, subscriptionOnly, limit, offset)
	if err != nil {
		Error(w, err)
		return
	}

	writePrivateCachedJSON(w, r, list)
}

// writePrivateCachedJSON writes v as JSON with a per-user private cache policy and ETag,
// answering 304 when the caller's If-None-Match matches.
func writePrivateCachedJSON(w http.ResponseWriter, r *http.Request, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		Error(w, err)
		return
	}
	etag := etagOf(body)
	// Identity-scoped: set cache metadata before evaluating If-None-Match so that
	// 304 responses also carry Vary, Cache-Control, and ETag (RFC 9110 §15.4.5).
	w.Header().Set("Vary", "Authorization")
	w.Header().Set("Cache-Control", "private, max-age=60")
	w.Header().Set("ETag", etag)
	w.Header().Set("Content-Type", "application/json")
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// GetAllMyTransactions handles GET /crowdfunding/me/transactions — requires JWT.
// Returns all Ledger transactions for the authenticated user across every initiative.
func (h *InitiativeHandler) GetAllMyTransactions(w http.ResponseWriter, r *http.Request) {
	principal := auth.PrincipalFromContext(r.Context())
	if principal == nil || principal.UserID == "" {
		Error(w, domain.ErrUnauthorized)
		return
	}

	txnTypeParam := strings.ToLower(r.URL.Query().Get("type"))
	var ledgerTxnType string
	switch txnTypeParam {
	case models.TransactionQueryTypeDonations:
		ledgerTxnType = models.TransactionTypeDonation
	case models.TransactionQueryTypeExpenses:
		ledgerTxnType = models.TransactionTypeReimbursement
	}

	limit, offset, ok := parsePaginationParams(w, r)
	if !ok {
		return
	}
	if limit <= 0 {
		limit = defaultTransactionPageSize
	} else if limit > maxTransactionPageSize {
		limit = maxTransactionPageSize
	}
	if offset < 0 {
		offset = 0
	}

	subscriptionOnly := r.URL.Query().Get("subscriptionOnly") == "true"

	list, err := h.svc.GetAllMyTransactions(r.Context(), h.svc.LedgerUserID(r.Context(), principal.Username, principal.UserID), ledgerTxnType, subscriptionOnly, limit, offset)
	if err != nil {
		Error(w, err)
		return
	}

	writePrivateCachedJSON(w, r, list)
}

// ListMyDonations handles GET /crowdfunding/me/donations — requires JWT.
// Returns the caller's donations (one-time and recurring) from the Ledger, the same
// source as GET /crowdfunding/me/transactions?type=donations, so aggregates built on it
// (e.g. Self Serve's Total Donated) agree with the donation history.
func (h *InitiativeHandler) ListMyDonations(w http.ResponseWriter, r *http.Request) {
	principal := auth.PrincipalFromContext(r.Context())
	if principal == nil || principal.UserID == "" {
		Error(w, domain.ErrUnauthorized)
		return
	}

	limit, offset, ok := parsePaginationParams(w, r)
	if !ok {
		return
	}
	if limit <= 0 {
		limit = defaultTransactionPageSize
	} else if limit > maxTransactionPageSize {
		limit = maxTransactionPageSize
	}
	if offset < 0 {
		offset = 0
	}

	list, err := h.svc.GetAllMyTransactions(r.Context(), h.svc.LedgerUserID(r.Context(), principal.Username, principal.UserID), models.TransactionTypeDonation, false, limit, offset)
	if err != nil {
		Error(w, err)
		return
	}
	writePrivateCachedJSON(w, r, map[string]any{
		"data": list.Data,
		"meta": models.PaginationMeta{Total: list.TotalCount, Limit: list.Limit, Offset: list.Offset},
	})
}

// GetMyDonationStats handles GET /crowdfunding/me/donations/stats — requires JWT.
// Returns the caller's total donated and initiatives supported, so Self Serve doesn't
// have to page through every donation to add them up.
func (h *InitiativeHandler) GetMyDonationStats(w http.ResponseWriter, r *http.Request) {
	principal := auth.PrincipalFromContext(r.Context())
	if principal == nil || principal.UserID == "" {
		Error(w, domain.ErrUnauthorized)
		return
	}

	stats, err := h.svc.GetMyDonationStats(r.Context(), h.svc.LedgerUserID(r.Context(), principal.Username, principal.UserID))
	if err != nil {
		Error(w, err)
		return
	}
	writePrivateCachedJSON(w, r, stats)
}

// GetTransactionsForUser handles GET /crowdfunding/initiatives/{id}/manage/transactions —
// requires JWT with access:me scope. Returns transactions for the caller's own initiative in
// any status, so owners can view their non-published initiative's transactions (the
// public endpoint resolves published-only).
func (h *InitiativeHandler) GetTransactionsForUser(w http.ResponseWriter, r *http.Request) {
	principal := auth.PrincipalFromContext(r.Context())
	if principal == nil || principal.Username == "" {
		Error(w, domain.ErrUnauthorized)
		return
	}

	initiativeID, err := h.svc.ResolveOwnedInitiativeID(r.Context(), chi.URLParam(r, "id"), principal.Username)
	if err != nil {
		Error(w, err)
		return
	}

	// Identity-scoped response — must not be shared-cacheable. Vary on Authorization
	// so any intermediary keys per-caller and never serves one owner's data to another.
	w.Header().Set("Vary", "Authorization")
	h.writeTransactions(w, r, initiativeID, "private, max-age=60")
}

// writeTransactions parses the shared transaction query params, fetches the Ledger
// transactions for the resolved initiative, and writes the JSON response with the
// given Cache-Control policy. Callers are responsible for resolving and authorizing
// initiativeID beforehand, and for choosing a cache policy appropriate to the route
// (public for the published-only endpoint, private for the identity-scoped one).
func (h *InitiativeHandler) writeTransactions(w http.ResponseWriter, r *http.Request, initiativeID, cacheControl string) {
	txnTypeParam := strings.ToLower(r.URL.Query().Get("type"))
	var ledgerTxnType string
	switch txnTypeParam {
	case models.TransactionQueryTypeDonations:
		ledgerTxnType = models.TransactionTypeDonation
	case models.TransactionQueryTypeExpenses:
		// Returns of unused funds (negative credits) are money out too (#489).
		ledgerTxnType = models.TransactionTypeOutgoing
	}

	limit, offset, ok := parsePaginationParams(w, r)
	if !ok {
		return
	}
	if limit <= 0 {
		limit = defaultTransactionPageSize
	} else if limit > maxTransactionPageSize {
		limit = maxTransactionPageSize
	}
	if offset < 0 {
		offset = 0
	}

	subscriptionOnly := r.URL.Query().Get("subscriptionOnly") == "true"
	categoryType := strings.TrimSpace(r.URL.Query().Get("categoryType"))

	if categoryType != "" {
		if txnTypeParam != models.TransactionQueryTypeDonations {
			Error(w, fmt.Errorf("%w: categoryType requires type=donations", domain.ErrInvalidInput))
			return
		}
		if err := validateCategoryType(categoryType); err != nil {
			Error(w, err)
			return
		}
		categorized, err := h.svc.GetCategoryTransactions(r.Context(), initiativeID, ledgerTxnType, categoryType, subscriptionOnly, limit, offset)
		if err != nil {
			Error(w, err)
			return
		}
		if err := writeCachedJSON(w, r, cacheControl, categorized); err != nil {
			Error(w, err)
		}
		return
	}

	list, err := h.svc.GetTransactions(r.Context(), initiativeID, ledgerTxnType, subscriptionOnly, limit, offset)
	if err != nil {
		Error(w, err)
		return
	}

	if err := writeCachedJSON(w, r, cacheControl, list); err != nil {
		Error(w, err)
	}
}

// ProcessApproval handles POST /crowdfunding/initiatives/{id}/process-approval/{action} — requires JWT.
// The caller's Username must appear in the AllowedApprovers list configured via
// ALLOWED_APPROVERS. {action} must be "approve" or "decline".
func (h *InitiativeHandler) ProcessApproval(w http.ResponseWriter, r *http.Request) {
	principal := auth.PrincipalFromContext(r.Context())
	if principal == nil || principal.Username == "" {
		Error(w, domain.ErrUnauthorized)
		return
	}

	// Validate action first to avoid reflecting unvalidated input in error messages.
	rawAction := chi.URLParam(r, "action")
	action, err := models.ParseApprovalAction(rawAction)
	if err != nil {
		Error(w, fmt.Errorf("%w: %s", domain.ErrInvalidInput, err))
		return
	}

	// Authorise: caller must be in the allowed approvers list.
	if !h.isApprover(principal) {
		h.logger.WarnContext(r.Context(), "initiative approval rejected: caller not in allowed list",
			"username", principal.Username,
			"userID", principal.UserID,
			"action", action,
			"initiative_id", chi.URLParam(r, "id"))
		Error(w, domain.ErrForbidden)
		return
	}

	id := chi.URLParam(r, "id")
	if !uuidPattern.MatchString(id) {
		resolved, resolveErr := h.svc.ResolveSlug(r.Context(), id)
		if resolveErr != nil {
			Error(w, resolveErr)
			return
		}
		id = resolved
	}
	updated, err := h.svc.ProcessApproval(r.Context(), id, action)
	if err != nil {
		Error(w, err)
		return
	}
	JSON(w, http.StatusOK, updated)
}

// Delete handles DELETE /crowdfunding/initiatives/{id} — requires JWT.
// The initiative's recurring donations are cancelled before it is deleted; if a
// cancellation fails, the request fails and the initiative stays in place.
func (h *InitiativeHandler) Delete(w http.ResponseWriter, r *http.Request) {
	principal := auth.PrincipalFromContext(r.Context())
	if principal == nil || principal.Username == "" {
		Error(w, domain.ErrUnauthorized)
		return
	}

	id := chi.URLParam(r, "id")
	if err := h.svc.Delete(r.Context(), id, principal.Username); err != nil {
		Error(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// GetOwnerInfo handles GET /crowdfunding/initiatives/{slug}/owner-info.
// Requires a valid bearer token with the access:manage scope (M2M only).
// Returns the email address and display name of the owner of the initiative with the given slug.
func (h *InitiativeHandler) GetOwnerInfo(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	info, err := h.svc.GetOwnerInfoBySlug(r.Context(), slug)
	if err != nil {
		Error(w, err)
		return
	}
	// PII response — must never be stored in shared or proxy caches.
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Vary", "Authorization")
	JSON(w, http.StatusOK, info)
}

// ListBeneficiaries handles GET /crowdfunding/initiatives/{id}/beneficiaries.
// Requires a valid bearer token with the access:manage scope (M2M only).
// Returns the email addresses of the current beneficiaries of the initiative with
// the given UUID, so the Reimbursement Service can confirm an expense submitter
// belongs to the initiative before emailing its owner for approval.
func (h *InitiativeHandler) ListBeneficiaries(w http.ResponseWriter, r *http.Request) {
	// PII endpoint: set before the lookup so error responses carry these headers too
	// and a 404 is never cached past the initiative's creation.
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Vary", "Authorization")
	id := chi.URLParam(r, "id")
	results, err := h.svc.ListBeneficiaries(r.Context(), id)
	if err != nil {
		Error(w, err)
		return
	}
	JSON(w, http.StatusOK, map[string]any{
		"data": results,
	})
}

// ListPublished handles GET /crowdfunding/initiatives/published-list.
// Requires a valid bearer token with the access:manage scope (M2M only).
// Returns the ID and Name of every published initiative, for use by the
// Reimbursement Service initiative picker.
func (h *InitiativeHandler) ListPublished(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Vary", "Authorization")
	results, err := h.svc.ListPublished(r.Context())
	if err != nil {
		Error(w, err)
		return
	}
	if results == nil {
		results = []models.InitiativeSummary{}
	}
	JSON(w, http.StatusOK, map[string]any{
		"data": results,
	})
}

// isApprover reports whether the principal is in the allowed approvers list.
// Identity is matched solely against Principal.Username — the LF SSO username
// claim.
func (h *InitiativeHandler) isApprover(principal *models.Principal) bool {
	return isApproverIn(h.allowedApprovers, principal)
}

// isApproverIn reports whether the principal's username is in approvers
// (ALLOWED_APPROVERS), case-insensitively.
func isApproverIn(approvers []string, principal *models.Principal) bool {
	if principal == nil || principal.Username == "" {
		return false
	}
	for _, a := range approvers {
		if strings.EqualFold(a, principal.Username) {
			return true
		}
	}
	return false
}

// etagOf returns a quoted ETag for the given response body using MD5.
func etagOf(body []byte) string {
	sum := md5.Sum(body) //nolint:gosec // MD5 is fine for ETags (not security-sensitive)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

func writeCachedJSON(w http.ResponseWriter, r *http.Request, cacheControl string, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	etag := etagOf(body)
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}
	w.Header().Set("Cache-Control", cacheControl)
	w.Header().Set("ETag", etag)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	return nil
}

func validateCategoryType(categoryType string) error {
	if categoryType == "" {
		return fmt.Errorf("%w: categoryType cannot be empty", domain.ErrInvalidInput)
	}
	if len([]rune(categoryType)) > 120 {
		return fmt.Errorf("%w: categoryType must be 120 characters or fewer", domain.ErrInvalidInput)
	}
	hasLetterOrDigit := false
	for _, r := range categoryType {
		if unicode.IsControl(r) {
			return fmt.Errorf("%w: categoryType contains control characters", domain.ErrInvalidInput)
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			hasLetterOrDigit = true
		}
	}
	if !hasLetterOrDigit {
		return fmt.Errorf("%w: categoryType must include at least one letter or number", domain.ErrInvalidInput)
	}
	if !categoryTypeAllowedRune.MatchString(categoryType) {
		return fmt.Errorf("%w: categoryType contains unsupported characters", domain.ErrInvalidInput)
	}
	return nil
}
