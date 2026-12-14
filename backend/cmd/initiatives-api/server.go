// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package main starts the initiatives API server.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain/models"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/handler"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/infrastructure/auth"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/infrastructure/clients"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/infrastructure/db"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/infrastructure/fga"
	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/service"
	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

// Server wraps the Chi router and all service dependencies.
type Server struct {
	router  *chi.Mux
	pool    *pgxpool.Pool
	cfg     *Config
	logger  *slog.Logger
	httpSrv *http.Server
	fgaConn *nats.Conn
	// emailCopies drains background email copies on shutdown; nil when unsupported.
	emailCopies interface{ WaitCopies(context.Context) error }
}

// NewServer wires up all dependencies and builds the Chi router.
func NewServer(ctx context.Context, cfg *Config, logger *slog.Logger) (*Server, error) {
	// Database pool
	pool, err := db.NewPool(ctx, db.PoolConfig{
		DSN:             cfg.Database.DSN,
		MaxConns:        cfg.Database.MaxConns,
		MinConns:        cfg.Database.MinConns,
		ConnMaxLifetime: cfg.Database.ConnMaxLifetime,
	})
	if err != nil {
		return nil, fmt.Errorf("database pool: %w", err)
	}

	// Repositories
	initiativeRepo := db.NewInitiativeRepository(pool)
	donationRepo := db.NewDonationRepository(pool)
	subscriptionRepo := db.NewSubscriptionRepository(pool)
	statisticsRepo := db.NewStatisticsRepository(pool)
	userRepo := db.NewUserRepository(pool)
	announcementRepo := db.NewAnnouncementRepository(pool)

	// Clients
	ledgerClient := clients.NewLedgerClient(clients.LedgerConfig{
		BaseURL: cfg.Ledger.BaseURL,
		APIKey:  cfg.Ledger.APIKey,
		Timeout: cfg.Ledger.Timeout,
	})
	stripeClient := clients.NewStripeClient(clients.StripeConfig{
		SecretKey: cfg.Stripe.SecretKey,
		Timeout:   cfg.Stripe.Timeout,
		ReturnURL: cfg.Stripe.ReturnURL,
	})
	s3Client, err := clients.NewS3PresignClient(ctx, clients.S3Config{
		BucketName:    cfg.S3.BucketName,
		Region:        cfg.S3.Region,
		PresignExpiry: cfg.S3.PresignExpiry,
	})
	if err != nil {
		return nil, fmt.Errorf("s3 client: %w", err)
	}

	// Reimbursement Service client — nil when REIMBURSEMENTS_API_URL is unset
	// (integration disabled; no sync calls are made).
	// Fail fast when URL is set but KEY is missing — the service would otherwise
	// silently fail every sync with 401/403.
	if err := validateReimbursementConfig(cfg.Reimbursement); err != nil {
		return nil, fmt.Errorf("reimbursement config: %w", err)
	}
	reimbursementClient := clients.NewReimbursementClient(clients.ReimbursementConfig{
		APIURL:                cfg.Reimbursement.APIURL,
		APIKey:                cfg.Reimbursement.APIKey,
		FrontendBase:          cfg.Email.FrontendBase,
		Timeout:               cfg.Reimbursement.Timeout,
		Auth0TokenURL:         cfg.Reimbursement.Auth0TokenURL,
		Auth0ClientID:         cfg.Reimbursement.Auth0ClientID,
		Auth0ClientPrivateKey: cfg.Reimbursement.Auth0ClientPrivateKey,
		Auth0Audience:         cfg.Reimbursement.Auth0Audience,
	})
	if reimbursementClient == nil {
		logger.Warn("REIMBURSEMENTS_API_URL is not set — Reimbursement Service sync is disabled")
	}

	// fga-sync NATS connection — optional; nil when FGA_NATS_URL is unset.
	// Shared by fga.NewNATSResolver (access-check request/reply for entity-writer
	// point checks, lfx-v2-crowdfunding#259), fga.NewPublisher (crowdfunding_initiative
	// tuple emission, lfx-crowdfunding#277), and the lfx-v2-email-service client
	// (lfx-crowdfunding#289) below.
	//
	// RetryOnFailedConnect: a transient fga-sync/NATS outage must not fail API
	// startup — Connect enters background reconnect instead of erroring.
	// Publisher/resolver callers see failures through their own calls, not
	// through this connection setup.
	var fgaConn *nats.Conn
	if cfg.FGA.NATSURL != "" {
		fgaConn, err = nats.Connect(cfg.FGA.NATSURL, nats.Timeout(cfg.FGA.Timeout), nats.RetryOnFailedConnect(true))
		if err != nil {
			return nil, fmt.Errorf("fga-sync nats connect: %w", err)
		}
	} else {
		logger.Warn("FGA_NATS_URL is not set — fga-sync access checks and email notifications are disabled")
	}

	// Email goes through lfx-v2-email-service on the same connection; a nil
	// sender makes every send return ErrEmailNotConfigured.
	var emailSender clients.EmailSender
	if fgaConn != nil {
		emailSender = clients.NewEmailClient(fgaConn, cfg.Email.FromDisplayName)
	}
	emailSvc := clients.NewEmailService(emailSender, cfg.Email.FrontendBase, cfg.Email.NotificationEmails, cfg.Email.CopyInbox, logger)
	emailCopies, _ := emailSvc.(interface{ WaitCopies(context.Context) error })

	// Services
	initiativeSvc := service.NewInitiativeService(initiativeRepo, userRepo, ledgerClient, stripeClient, emailSvc, reimbursementClient, logger)
	var roleResolver fga.EntityRoleResolver
	if fgaConn != nil {
		initiativeSvc.SetFGAPublisher(fga.NewPublisher(fgaConn))
		roleResolver = fga.NewNATSResolver(fgaConn, cfg.FGA.Timeout)
		initiativeSvc.SetEntityRoleResolver(roleResolver)
	}
	if cfg.LFXAPIBaseURL != "" {
		// ponytail: fixed 5s timeout; make it configurable if the gateway needs tuning.
		initiativeSvc.SetProjectLookup(clients.NewProjectLookup(cfg.LFXAPIBaseURL, 5*time.Second))
	} else {
		logger.Warn("LFX_API_BASE_URL is not set — project attribution is rejected (cannot verify the project is public)")
	}
	initiativeSvc.SetSubscriptionRepo(subscriptionRepo)
	donorPrivacyRepo := db.NewDonorPrivacyRepository(pool)
	initiativeSvc.SetDonorPrivacyRepo(donorPrivacyRepo)
	// b2b_org logos for org donors (#472): filled on save and by b2b-org-backfill.
	orgLogoRepo := db.NewOrgLogoRepository(pool)
	initiativeSvc.SetOrgLogoRepo(orgLogoRepo)
	donationSvc := service.NewDonationService(donationRepo, initiativeRepo, userRepo, stripeClient)
	donationSvc.SetDonorPrivacyRepo(donorPrivacyRepo)
	donationSvc.SetOrgLogoRepo(orgLogoRepo)
	subscriptionSvc := service.NewSubscriptionService(subscriptionRepo, initiativeRepo, userRepo, stripeClient)
	subscriptionSvc.SetDonorPrivacyRepo(donorPrivacyRepo)
	subscriptionSvc.SetOrgLogoRepo(orgLogoRepo)
	if fgaConn != nil {
		memberClient := clients.NewMemberClient(fgaConn)
		donationSvc.SetB2BOrgResolver(memberClient)
		subscriptionSvc.SetB2BOrgResolver(memberClient)
	}
	paymentSvc := service.NewPaymentService(userRepo, stripeClient)
	// Offline org donations recorded by approvers (#464).
	offlineLedger, ok := ledgerClient.(service.OfflineLedgerPoster)
	if !ok {
		return nil, fmt.Errorf("ledger client does not support offline donation posts")
	}
	offlineDonationSvc := service.NewOfflineDonationService(donationRepo, initiativeRepo, userRepo, offlineLedger)
	offlineDonationSvc.SetOrgLogoRepo(orgLogoRepo)
	if fgaConn != nil {
		offlineDonationSvc.SetB2BOrgResolver(clients.NewMemberClient(fgaConn))
	}
	offlineDonationH := handler.NewOfflineDonationHandler(offlineDonationSvc, cfg.Approval.AllowedApprovers)
	// Returns and payouts recorded by approvers (#489).
	adjustmentLedger, ok := ledgerClient.(service.AdjustmentLedgerPoster)
	if !ok {
		return nil, fmt.Errorf("ledger client does not support ledger adjustment posts")
	}
	adjustmentSvc := service.NewLedgerAdjustmentService(db.NewLedgerAdjustmentRepository(pool), initiativeRepo, userRepo, adjustmentLedger)
	if fgaConn != nil {
		adjustmentSvc.SetB2BOrgResolver(clients.NewMemberClient(fgaConn))
	}
	adjustmentH := handler.NewLedgerAdjustmentHandler(adjustmentSvc, cfg.Approval.AllowedApprovers)
	statisticsSvc := service.NewStatisticsService(statisticsRepo, ledgerClient)
	statisticsSvc.SetDonorPrivacyRepo(donorPrivacyRepo)
	statisticsSvc.SetOrgLogoRepo(orgLogoRepo)
	announcementSvc := service.NewAnnouncementService(announcementRepo, initiativeRepo, userRepo)
	if roleResolver != nil {
		announcementSvc.SetEntityRoleResolver(roleResolver)
	}

	// JWT authenticator
	jwtAuth, err := auth.NewJWTAuthenticator(ctx, auth.JWTAuthConfig{
		JWKSURL:                    cfg.JWT.JWKSURL,
		Audience:                   cfg.JWT.Audience,
		Issuer:                     cfg.JWT.Issuer,
		ClockSkew:                  cfg.JWT.ClockSkew,
		AllowMockPrincipalBypass:   cfg.Local.AllowMockLocalPrincipalBypass,
		DisabledMockLocalPrincipal: cfg.Local.DisabledMockLocalPrincipal,
	}, logger)
	if err != nil {
		return nil, fmt.Errorf("jwt authenticator: %w", err)
	}
	if jwtAuth.IsBypassActive() {
		logger.Warn("!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!")
		logger.Warn("!!! JWT AUTHENTICATION IS DISABLED — ALL REQUESTS ARE    !!!")
		logger.Warn("!!! TREATED AS AUTHENTICATED. NEVER USE IN PRODUCTION.   !!!")
		logger.Warn("!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!")
	}

	// Handlers
	initiativeH := handler.NewInitiativeHandler(initiativeSvc, cfg.Approval.AllowedApprovers, logger)
	donationH := handler.NewDonationHandler(donationSvc)
	subscriptionH := handler.NewSubscriptionHandler(subscriptionSvc)
	paymentH := handler.NewPaymentHandler(paymentSvc)
	statisticsH := handler.NewStatisticsHandler(statisticsSvc)
	webhookH := handler.NewWebhookHandler(stripeClient, ledgerClient, donationRepo, subscriptionRepo, emailSvc, cfg.Stripe.WebhookSecret, logger, cfg.Stripe.AckUnimplementedWebhooks, cfg.Stripe.V2RaceWindow)
	webhookH.SetDonorPrivacyRepo(donorPrivacyRepo)
	uploadH := handler.NewUploadHandler(s3Client)
	expenseH := handler.NewExpenseHandler(reimbursementClient, userRepo)
	announcementH := handler.NewAnnouncementHandler(announcementSvc)
	orgLogoH := handler.NewOrgLogoHandler(orgLogoRepo)

	// UserInfo client — fetches full profile from Auth0 on login sync.
	// In bypass mode (local dev) there is no real Auth0, so use a mock fetcher.
	var userInfoFetcher auth.UserInfoFetcher
	if jwtAuth.IsBypassActive() {
		userInfoFetcher = auth.NewMockUserInfoFetcher(cfg.Local.DisabledMockLocalPrincipal)
	} else {
		userInfoFetcher, err = auth.NewUserInfoClient(cfg.JWT.Issuer, nil)
		if err != nil {
			return nil, fmt.Errorf("userinfo client: %w", err)
		}
	}
	// Heimdall tokens on /me carry no name (and usually no email), so login
	// sync reads them from auth-service on the same NATS connection
	// (lfx-crowdfunding#387).
	var profileLookup handler.ProfileLookup
	if fgaConn != nil {
		profileLookup = clients.NewAuthServiceClient(fgaConn)
	}
	userH := handler.NewUserHandler(userRepo, userInfoFetcher, profileLookup, logger)

	// Router
	r := chi.NewRouter()
	r.Use(chimiddleware.RequestID)
	r.Use(chimiddleware.Recoverer)
	r.Use(handler.LimitRequestBody(handler.MaxRequestBodyBytes))
	// otelhttp must sit inside Chi's Timeout middleware so that its
	// RespWriterWrapper only ever sees one WriteHeader call. If otelhttp
	// wraps the outer http.Server handler it observes both Chi's 504 timeout
	// response AND the handler's own error write, causing a "superfluous
	// response.WriteHeader" warning on every timed-out request.
	r.Use(func(next http.Handler) http.Handler {
		return otelhttp.NewHandler(next, "initiatives-api")
	})
	// Chi's context timeout must be shorter than the HTTP WriteTimeout so the
	// handler has time to write a graceful 504 before the server closes the
	// connection. 80% of WriteTimeout is a safe margin.
	// When WriteTimeout is 0 (disabled) the computed value is also 0, which
	// causes chimiddleware.Timeout to panic. Skip the middleware in that case.
	if chiTimeout := cfg.Server.WriteTimeout * 4 / 5; chiTimeout > 0 {
		r.Use(chimiddleware.Timeout(chiTimeout))
	}

	// Health endpoints (no auth)
	r.Get("/livez", handleLivez)
	r.Get("/healthz", handleLivez)
	r.Get("/readyz", handleReadyz(pool))

	// API routes, registered relative to a namespace prefix so the same
	// handlers can be mounted under both prefixes below.
	apiRoutes := func(r chi.Router) {
		// Stripe webhook (no JWT — uses its own HMAC signature validation)
		r.Post("/stripe/webhook", webhookH.Handle)

		// Public API (no auth)
		r.Get("/statistics", statisticsH.GetPlatform)
		r.Get("/statistics/platform", statisticsH.GetPlatformDetails)
		r.Get("/statistics/monthly", statisticsH.GetPlatformMonthly)
		r.Get("/statistics/recent-donations", statisticsH.GetRecentDonations)
		r.Get("/statistics/investing-companies", statisticsH.GetInvestingCompanies)
		r.Get("/initiatives", initiativeH.List)
		r.Get("/initiatives/{id}/announcements", announcementH.List)

		// Initiative detail — public for published initiatives; approvers may also
		// view non-published initiatives if a valid token is supplied.
		r.With(jwtAuth.OptionalMiddleware).Get("/initiatives/{id}", initiativeH.GetByID)
		r.Get("/initiatives/{id}/transactions", initiativeH.GetTransactions)

		// Rejects an Auth0 caller whose sub differs from the legacy_user_id bound to
		// the row their username claim resolves to. Every route whose handler
		// resolves the caller by principal.Username must carry it.
		subjectBinding := auth.RequireSubjectBinding(userRepo.GetByUsername, logger)

		// Writer mutations on a specific initiative: creator or a writer on its
		// attributed entity (service-side canManage; Heimdall guards on writer).
		// Initiative-scoped rather than identity-scoped, so they live outside /me.
		// The /me aliases below stay until Self Serve migrates.
		initiativeWriterRoutes := func(r chi.Router) {
			// Full payload in any status, for managers only (Heimdall: writer).
			r.Get("/initiatives/{id}/manage", initiativeH.GetForUser)
			r.Get("/initiatives/{id}/manage/transactions", initiativeH.GetTransactionsForUser)
			r.Patch("/initiatives/{id}", initiativeH.Update)
			// Creator-only (Heimdall: owner), unlike the rest of this group.
			r.Put("/initiatives/{id}/attribution", initiativeH.UpdateAttribution)
			r.Delete("/initiatives/{id}", initiativeH.Delete)
			r.Post("/initiatives/{id}/announcements", announcementH.Create)
			r.Put("/initiatives/{id}/announcements/{announcementId}", announcementH.Update)
			r.Delete("/initiatives/{id}/announcements/{announcementId}", announcementH.Delete)
		}
		r.With(jwtAuth.Middleware, jwtAuth.RequireScope(auth.ScopeMe), subjectBinding).Group(initiativeWriterRoutes)

		// Per-entity lists for the Org/Project lens pages: all initiatives
		// attributed to one parent, guarded at Heimdall on writer for that parent.
		// Org donations are guarded on auditor instead (#413).
		r.With(jwtAuth.Middleware, jwtAuth.RequireScope(auth.ScopeMe)).Group(func(r chi.Router) {
			r.Get("/organizations/{uid}/initiatives", initiativeH.ListByAttribution(models.AttributionOrganization))
			r.Get("/organizations/{uid}/donations", donationH.ListForOrganization)
			r.Get("/projects/{uid}/initiatives", initiativeH.ListByAttribution(models.AttributionProject))
		})

		// Slug-to-UID resolver — requires a valid bearer token (any scope); no
		// specific scope is enforced because its callers (the Self Serve BFF and
		// Heimdall's crowdfunding_slug_resolver_contextualizer) forward the
		// end user's token, which may hold any scope, and Ledger sends an M2M
		// token. Service-to-service: not meant for browsers, mirroring
		// lfx-v2-project-service's equivalent.
		r.With(jwtAuth.Middleware).Get("/initiatives/slug-to-uid/{slug}", initiativeH.ResolveSlugToUID)

		// Protected API — requires a valid bearer token with access:me scope.
		// All routes are under {prefix}/me/* to make the identity-scoped contract explicit.
		r.Route("/me", func(r chi.Router) {
			r.Use(jwtAuth.Middleware)
			r.Use(jwtAuth.RequireScope(auth.ScopeMe))
			r.Use(subjectBinding)

			// Profile sync — calls Auth0 UserInfo, writes to DB.
			r.Patch("/", userH.SyncProfile)

			// Caller's own initiatives, donations, and subscriptions.
			r.Get("/initiatives", initiativeH.ListForUser)
			r.Get("/donations/csv", donationH.ExportOrgCSV)
			r.Get("/donations/stats", initiativeH.GetMyDonationStats)
			r.Get("/donations", initiativeH.ListMyDonations)
			r.Get("/transactions", initiativeH.GetAllMyTransactions)
			r.Get("/subscriptions", subscriptionH.ListForUser)
			r.Get("/subscriptions/{id}", subscriptionH.GetForUser)
			// Donor's choice to hide their name on donor lists (#466).
			r.Patch("/donations/{id}", donationH.SetAnonymous)
			r.Patch("/subscriptions/{id}", subscriptionH.SetAnonymous)

			// Payment account (saved card for 3DS flows).
			r.Post("/setup-intent", paymentH.CreateSetupIntent)
			r.Post("/payment-method", paymentH.AttachPaymentMethod)
			r.Get("/payment-account", paymentH.GetPaymentAccount)
			r.Delete("/payment-method", paymentH.DeletePaymentMethod)

			// Logo uploads (used during initiative creation by the owning user).
			r.Post("/presigned-url", uploadH.CreatePresignedURL)

			// Stored b2b_org logos for the donate drawer's org typeahead (#472).
			// Not the caller's own data, but signed-in only: only donors need it.
			r.Get("/org-logos", orgLogoH.List)

			// Whether the caller is an approver, so the UI shows approver actions (#464).
			r.Get("/approver", offlineDonationH.GetApproverStatus)

			// Caller's own donor history on an initiative, and initiative create
			// (the owner is always the caller). Manager reads and writes live
			// outside /me under /initiatives/{id} (lfx-crowdfunding#341).
			r.Get("/initiatives/{id}/my-transactions", initiativeH.GetMyTransactions)
			r.Post("/initiatives", initiativeH.Create)

			// Donations and subscriptions on a specific initiative (caller is the donor).
			r.Get("/initiatives/{id}/donations", donationH.List)
			r.Post("/initiatives/{id}/donations", donationH.Create)
			r.Get("/initiatives/{id}/subscriptions", subscriptionH.List)
			r.Post("/initiatives/{id}/subscriptions", subscriptionH.Create)
			r.Delete("/subscriptions/{id}", subscriptionH.Cancel)
		})

		// Approval route — caller is an approver (allowlist check), not the resource owner.
		// Lives outside the /me group because the URL is initiative-scoped rather than
		// identity-scoped; the handler enforces its own approver allowlist check.
		// TODO: when M2M approver tokens are issued, switch to RequireScope(auth.ScopeManage).
		// For now all callers hold user tokens with access:me, so that scope is used.
		r.With(jwtAuth.Middleware, jwtAuth.RequireScope(auth.ScopeMe), subjectBinding).
			Post("/initiatives/{id}/process-approval/{action}", initiativeH.ProcessApproval)

		// Offline org donations (#464) and ledger adjustments (#489) — approvers
		// only, checked like process-approval: the approvers team at Heimdall
		// and ALLOWED_APPROVERS in the handler.
		r.With(jwtAuth.Middleware, jwtAuth.RequireScope(auth.ScopeMe), subjectBinding).Group(func(r chi.Router) {
			r.Get("/offline-donations", offlineDonationH.List)
			r.Post("/offline-donations", offlineDonationH.Create)
			r.Get("/ledger-adjustments", adjustmentH.List)
			r.Post("/ledger-adjustments", adjustmentH.Create)
		})

		// M2M routes — require a valid bearer token with access:manage scope.
		// These endpoints are for service-to-service callers, not end users.
		r.With(jwtAuth.Middleware, jwtAuth.RequireScope(auth.ScopeManage)).
			Get("/initiatives/{slug}/owner-info", initiativeH.GetOwnerInfo)
		r.With(jwtAuth.Middleware, jwtAuth.RequireScope(auth.ScopeManage)).
			Get("/initiatives/{id}/beneficiaries", initiativeH.ListBeneficiaries)
		r.With(jwtAuth.Middleware, jwtAuth.RequireScope(auth.ScopeManage)).
			Get("/initiatives/published-list", initiativeH.ListPublished)

		// Expense action — proxies action to the Reimbursement Service.
		// Requires a valid bearer token (any scope) because the caller arrives via
		// an email link and may hold a minimal token. Authorization is per report,
		// in the handler: the caller's email must be one the RS sent the approval
		// email to (initiative owner, or Travel Fund admin).
		r.With(jwtAuth.Middleware, subjectBinding).
			Post("/expense/{action}/{reportId}", expenseH.ProcessAction)
	}

	// Canonical namespace: /crowdfunding/*. Follows the LFX v2 gateway
	// convention — each service owns a product/resource prefix at the root
	// of the shared lfx-api host, with no version segment in the path.
	// Versioning, when needed, is a `v` query parameter (see
	// lfx-v2-helm/docs/entity-design.md and e.g. /query/resources?v=1).
	r.Route("/crowdfunding", apiRoutes)

	addr := fmt.Sprintf(":%d", cfg.Server.Port)
	httpSrv := &http.Server{
		Addr:         addr,
		Handler:      r,
		ReadTimeout:  cfg.Server.ReadTimeout,
		WriteTimeout: cfg.Server.WriteTimeout,
		IdleTimeout:  cfg.Server.IdleTimeout,
	}

	return &Server{
		router:      r,
		pool:        pool,
		cfg:         cfg,
		logger:      logger,
		httpSrv:     httpSrv,
		fgaConn:     fgaConn,
		emailCopies: emailCopies,
	}, nil
}

// Start begins listening for HTTP requests.
func (s *Server) Start() error {
	s.logger.Info("server listening", "addr", s.httpSrv.Addr)
	return s.httpSrv.ListenAndServe()
}

// Shutdown performs a graceful shutdown with the configured timeout.
func (s *Server) Shutdown() {
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.Server.ShutdownTimeout)
	defer cancel()
	if err := s.httpSrv.Shutdown(ctx); err != nil {
		s.logger.Error("graceful shutdown error", "error", err)
	}
	// Drain background email copies before closing the NATS connection they use.
	if s.emailCopies != nil {
		if err := s.emailCopies.WaitCopies(ctx); err != nil {
			s.logger.Warn("email copies still in flight at shutdown", "error", err)
		}
	}
	if s.fgaConn != nil {
		s.fgaConn.Close()
	}
	s.pool.Close()
}

func handleLivez(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

func handleReadyz(pool *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if err := pool.Ping(ctx); err != nil {
			http.Error(w, `{"status":"unavailable"}`, http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}
}
