// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package auth provides JWT validation for Heimdall-minted tokens.
package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/auth0/go-jwt-middleware/v2/jwks"
	"github.com/auth0/go-jwt-middleware/v2/validator"

	"github.com/linuxfoundation/lfx-v2-initiatives-service/internal/domain/models"
)

// DefaultClockSkew is the default leeway applied when validating JWT expiry.
const DefaultClockSkew = 5 * time.Second

// ScopeMe is the OAuth2 scope required for /me-style (user-issued token) routes.
const ScopeMe = "access:me"

// ScopeManage is the OAuth2 scope reserved for privileged admin/M2M routes.
// Guards the M2M owner-info, beneficiaries and published-list routes. Bypass mode grants this
// scope so local dev keeps working.
const ScopeManage = "access:manage"

// contextKey is an unexported type for context keys to avoid collisions.
type contextKey int

const principalKey contextKey = iota

// JWTAuthConfig configures the JWT authenticator. Only tokens minted by
// Heimdall's create_jwt finalizer are accepted, so every authenticated request
// has passed the gateway's RuleSet/OpenFGA checks (lfx-crowdfunding#311).
type JWTAuthConfig struct {
	// JWKSURL, Audience and Issuer are Heimdall's (HEIMDALL_JWKS_URL,
	// HEIMDALL_JWT_AUDIENCE, HEIMDALL_JWT_ISSUER).
	JWKSURL   string
	Audience  string
	Issuer    string
	ClockSkew time.Duration
	// AllowMockPrincipalBypass must be true to permit DisabledMockLocalPrincipal.
	// Keep false in all shared/non-local environments.
	AllowMockPrincipalBypass bool
	// DisabledMockLocalPrincipal sets a static principal for local dev — empty in production.
	DisabledMockLocalPrincipal string
}

// JWTClaims extends standard JWT claims with LFX-specific fields.
type JWTClaims struct {
	Subject string `json:"sub"`
	// Principal is the platform's subject claim: Heimdall's create_jwt finalizer
	// stamps "principal" and never "sub" (lfx-v2-helm charts/lfx-platform/values.yaml,
	// create_jwt claims template), matching the shape lfx-v2-member-service and
	// lfx-v2-meeting-service parse. Falls into Subject in parseClaims.
	Principal string `json:"principal"`
	Username  string `json:"https://sso.linuxfoundation.org/claims/username"`
	SSOEmail  string `json:"https://sso.linuxfoundation.org/claims/email"`
	// Scope is a space-separated list of OAuth2 scopes granted to this token.
	// Route-group middleware checks for access:me or access:manage.
	Scope         string `json:"scope"`
	Email         string `json:"email"` // standard claim; prefer SSOEmail when both present
	EmailVerified bool   `json:"email_verified"`
	Name          string `json:"name"`
	GivenName     string `json:"given_name"`
	FamilyName    string `json:"family_name"`
	Picture       string `json:"picture"`
}

// effectiveEmail returns the canonical email address for the token.
// The LF SSO namespaced claim takes precedence over the standard "email" claim,
// matching how Auth0 injects profile data into access tokens.
func (c *JWTClaims) effectiveEmail() string {
	if v := strings.TrimSpace(c.SSOEmail); v != "" {
		return v
	}
	return strings.TrimSpace(c.Email)
}

// effectiveUsername returns the LF SSO username used to resolve the caller's
// CF user row (service.GetByUsername). Auth0 tokens carry it as the
// namespaced "username" claim; Heimdall-issued tokens (LFXV2-3351) are not
// guaranteed to set that claim and instead carry the plain LF username
// directly as their subject claim, which parseClaims normalizes into Subject
// from "principal" (doc backend/docs/rewrite/12-fga-authorization-model.md,
// "Heimdall/CF principals are plain usernames, no auth0| prefix") — fall
// back to Subject so user resolution doesn't silently break for those tokens.
//
// A brand-new account's first Heimdall token carries its Auth0 subject
// ("auth0|jdoe") as the principal, before Auth0 sets the username claim. For
// those, the username is recovered from the subject (see
// usernameFromAuth0Subject), so the first login resolves to the same row as
// every later login.
func (c *JWTClaims) effectiveUsername() string {
	if v := strings.TrimSpace(c.Username); v != "" {
		return v
	}
	sub := strings.TrimSpace(c.Subject)
	if username, ok := usernameFromAuth0Subject(sub); ok {
		return username
	}
	return sub
}

// LF SSO usernames that auth-service's username_to_sub passes through as-is
// (lfx-v2-auth-service internal/service/username_mapping.go): it maps a
// "safe" username to auth0|<username> and hashes every other one.
var (
	safeUsernameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,58}[A-Za-z0-9]$`)
	hexUsernameRE  = regexp.MustCompile(`^[0-9a-f]{24,60}$`)
)

// usernameFromAuth0Subject inverts username_to_sub for safe usernames:
// "auth0|jdoe" yields "jdoe". It reports false for any other subject, including
// the hashed auth0|<base58> form, which can't be inverted, and other
// connections' subjects (e.g. github|123).
func usernameFromAuth0Subject(sub string) (string, bool) {
	name, ok := strings.CutPrefix(sub, "auth0|")
	if !ok || !safeUsernameRE.MatchString(name) || hexUsernameRE.MatchString(name) {
		return "", false
	}
	return name, true
}

const (
	authCategoryUnknown                    = "unknown"
	authCategoryMissingAuthorizationHeader = "missing_authorization_header"
	authCategoryMalformedAuthorization     = "malformed_authorization_header"
	authCategoryMissingBearerToken         = "missing_bearer_token"
	authCategoryMissingSubject             = "missing_subject"
	authCategoryContextClosed              = "authenticator_context_closed"
	authCategoryValidatorNotConfigured     = "validator_not_configured"
	authCategoryInvalidTokenFormat         = "invalid_token_format"
	authCategoryTokenExpired               = "token_expired"
	authCategoryInvalidAudience            = "invalid_audience"
	authCategoryInvalidIssuer              = "invalid_issuer"
	authCategoryInvalidSignature           = "invalid_signature"
	authCategoryTokenValidationFailed      = "token_validation_failed"
)

// anonymousPrincipal is the literal principal Heimdall's create_jwt finalizer
// stamps for anonymous_authenticator pipelines (lfx-v2-helm
// charts/lfx-platform/values.yaml). It must never be treated as a real subject.
const anonymousPrincipal = "_anonymous"

var (
	errMissingAuthorizationHeader = errors.New("missing Authorization header")
	errInvalidAuthorizationHeader = errors.New("invalid Authorization header format")
	errMissingBearerToken         = errors.New("missing bearer token")
	errMissingSubjectClaim        = errors.New("missing subject claim")
	errAuthenticatorContextClosed = errors.New("JWT authenticator context closed")
	errValidatorNotConfigured     = errors.New("JWT validator is not set up")
)

// JWTAuthenticator validates JWTs using a JWKS endpoint.
type JWTAuthenticator struct {
	cfg       JWTAuthConfig
	baseCtx   context.Context
	validator *validator.Validator
	logger    *slog.Logger
}

// NewJWTAuthenticator creates a JWTAuthenticator backed by Heimdall's JWKS URL.
// ctx gates the authenticator lifecycle; once canceled, token validation fails fast.
// Set DisabledMockLocalPrincipal (without JWKSURL) to skip JWKS for local dev.
func NewJWTAuthenticator(ctx context.Context, cfg JWTAuthConfig, logger *slog.Logger) (*JWTAuthenticator, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// Normalize constructor inputs before wiring the provider/parser.
	jwksURLStr := strings.TrimSpace(cfg.JWKSURL)
	audience := strings.TrimSpace(cfg.Audience)
	issuer := strings.TrimSpace(cfg.Issuer)
	mockPrincipal := strings.TrimSpace(cfg.DisabledMockLocalPrincipal)
	clockSkew := cfg.ClockSkew
	if clockSkew == 0 {
		clockSkew = DefaultClockSkew
	}
	cfg.JWKSURL = jwksURLStr
	cfg.Audience = audience
	cfg.Issuer = issuer
	cfg.DisabledMockLocalPrincipal = mockPrincipal
	cfg.ClockSkew = clockSkew

	if mockPrincipal != "" {
		if !cfg.AllowMockPrincipalBypass {
			return nil, errors.New("DISABLED_MOCK_LOCAL_PRINCIPAL requires ALLOW_MOCK_LOCAL_PRINCIPAL_BYPASS=true")
		}
		if jwksURLStr != "" {
			return nil, fmt.Errorf(
				"DISABLED_MOCK_LOCAL_PRINCIPAL and HEIMDALL_JWKS_URL are mutually exclusive: " +
					"remove DISABLED_MOCK_LOCAL_PRINCIPAL before deploying to an environment with a real JWKS endpoint",
			)
		}
		return &JWTAuthenticator{
			cfg:     cfg,
			baseCtx: ctx,
			logger:  logger,
		}, nil
	}

	if audience == "" {
		return nil, errors.New("HEIMDALL_JWT_AUDIENCE is required")
	}
	if issuer == "" {
		return nil, errors.New("HEIMDALL_JWT_ISSUER is required")
	}
	if jwksURLStr == "" {
		return nil, errors.New("HEIMDALL_JWKS_URL is required")
	}

	jwtValidator, err := newJWKSValidator(ctx, jwksURLStr, audience, issuer, clockSkew)
	if err != nil {
		return nil, err
	}

	return &JWTAuthenticator{
		cfg:       cfg,
		baseCtx:   ctx,
		validator: jwtValidator,
		logger:    logger,
	}, nil
}

// newJWKSValidator builds a validator.Validator for Heimdall-minted tokens.
// Heimdall's issuer is the bare string "heimdall" (not a URL), its JWKS is
// served over plain in-cluster HTTP, and its create_jwt finalizer signs with
// PS256, so there are no https/absolute-issuer checks here.
func newJWKSValidator(ctx context.Context, jwksURLStr, audience, issuer string, clockSkew time.Duration) (*validator.Validator, error) {
	issuerURL, err := url.Parse(issuer)
	if err != nil {
		return nil, fmt.Errorf("parse issuer URL: %w", err)
	}
	jwksURL, err := url.Parse(jwksURLStr)
	if err != nil {
		return nil, fmt.Errorf("parse JWKS URL: %w", err)
	}
	if !jwksURL.IsAbs() || jwksURL.Host == "" {
		return nil, errors.New("HEIMDALL_JWKS_URL must be an absolute URL")
	}
	jwksProvider := jwks.NewCachingProvider(issuerURL, 5*time.Minute, jwks.WithCustomJWKSURI(jwksURL))
	keyFunc := func(reqCtx context.Context) (interface{}, error) {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("%w: %s", errAuthenticatorContextClosed, err)
		}
		ctxForKey, cancel := withValidatorRequestContext(ctx, reqCtx, 15*time.Second)
		defer cancel()
		return jwksProvider.KeyFunc(ctxForKey)
	}
	jwtValidator, err := validator.New(
		keyFunc,
		validator.PS256,
		issuer,
		[]string{audience},
		validator.WithCustomClaims(func() validator.CustomClaims { return &JWTClaims{} }),
		validator.WithAllowedClockSkew(clockSkew),
	)
	if err != nil {
		return nil, fmt.Errorf("build JWT validator: %w", err)
	}
	return jwtValidator, nil
}

// Validate satisfies validator.CustomClaims.
func (c *JWTClaims) Validate(_ context.Context) error {
	// Use effectiveEmail so that the SSO email claim satisfies email_verified,
	// matching the precedence logic in effectiveEmail().
	if c.EmailVerified && c.effectiveEmail() == "" {
		return errors.New("email_verified requires email")
	}
	return nil
}

// IsBypassActive reports whether JWT validation is bypassed (local dev only).
func (a *JWTAuthenticator) IsBypassActive() bool {
	return a.cfg.DisabledMockLocalPrincipal != ""
}

// Middleware returns an http.Handler middleware that validates the Bearer token
// and stores the Principal in the request context. Returns 401 on failure.
func (a *JWTAuthenticator) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.cfg.DisabledMockLocalPrincipal != "" {
			ctx := ContextWithPrincipal(r.Context(), &models.Principal{
				UserID:        a.cfg.DisabledMockLocalPrincipal,
				Username:      a.cfg.DisabledMockLocalPrincipal,
				Email:         a.cfg.DisabledMockLocalPrincipal + "@local.dev",
				EmailVerified: true,
				// Grant both scopes in bypass mode so all route groups work locally.
				Scope:        ScopeMe + " " + ScopeManage,
				IsMockBypass: true,
			})
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		claims, err := a.extractAndValidate(r)
		if err != nil {
			a.logger.WarnContext(r.Context(), "auth: token validation failed", "category", authFailureCategory(err), "error", err, "path", r.URL.Path)
			jsonError(w, http.StatusUnauthorized, "invalid or missing token")
			return
		}

		principalUserID := strings.TrimSpace(claims.Subject)
		principalUsername := claims.effectiveUsername()
		if principalUserID == "" {
			a.logger.WarnContext(r.Context(), "auth: empty subject in token", "category", authCategoryMissingSubject, "path", r.URL.Path)
			jsonError(w, http.StatusUnauthorized, "invalid token claims")
			return
		}

		principal := &models.Principal{
			UserID:        principalUserID,
			Username:      principalUsername,
			Scope:         claims.Scope,
			Email:         claims.effectiveEmail(),
			EmailVerified: claims.EmailVerified,
			Name:          claims.Name,
			GivenName:     claims.GivenName,
			FamilyName:    claims.FamilyName,
			Picture:       claims.Picture,
			// Only Heimdall-minted tokens pass extractAndValidate.
			IsHeimdallIssued: true,
		}
		next.ServeHTTP(w, r.WithContext(ContextWithPrincipal(r.Context(), principal)))
	})
}

// OptionalMiddleware is like Middleware but never rejects the request.
// If a valid token is present the Principal is stored in the context;
// if the token is absent or invalid the request continues with no principal.
func (a *JWTAuthenticator) OptionalMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.cfg.DisabledMockLocalPrincipal != "" {
			ctx := ContextWithPrincipal(r.Context(), &models.Principal{
				UserID:        a.cfg.DisabledMockLocalPrincipal,
				Username:      a.cfg.DisabledMockLocalPrincipal,
				Email:         a.cfg.DisabledMockLocalPrincipal + "@local.dev",
				EmailVerified: true,
				Scope:         ScopeMe + " " + ScopeManage,
				IsMockBypass:  true,
			})
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		claims, err := a.extractAndValidate(r)
		if err == nil {
			if claims != nil && claims.Subject != "" {
				principal := &models.Principal{
					UserID:        claims.Subject,
					Username:      claims.effectiveUsername(),
					Scope:         claims.Scope,
					Email:         claims.effectiveEmail(),
					EmailVerified: claims.EmailVerified,
					Name:          claims.Name,
					GivenName:     claims.GivenName,
					FamilyName:    claims.FamilyName,
					Picture:       claims.Picture,
					// Only Heimdall-minted tokens pass extractAndValidate.
					IsHeimdallIssued: true,
				}
				r = r.WithContext(ContextWithPrincipal(r.Context(), principal))
			}
		}
		next.ServeHTTP(w, r)
	})
}

// RequireScope returns a middleware that enforces the given OAuth2 scope is
// present in the authenticated principal. Must be used after Middleware.
// Returns 403 Forbidden when the scope is absent.
func (a *JWTAuthenticator) RequireScope(scope string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p := PrincipalFromContext(r.Context())
			if p == nil {
				// Defensive: Middleware always runs first in production route groups,
				// so this branch is only reachable in misconfigured test setups.
				jsonError(w, http.StatusUnauthorized, "authentication required")
				return
			}
			if !hasScope(p.Scope, scope) {
				a.logger.WarnContext(r.Context(), "auth: insufficient scope",
					"required", scope, "path", r.URL.Path)
				jsonError(w, http.StatusForbidden, "insufficient scope")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// hasScope reports whether the space-separated scope string contains required.
func hasScope(scopeStr, required string) bool {
	for _, s := range strings.Fields(scopeStr) {
		if s == required {
			return true
		}
	}
	return false
}

func (a *JWTAuthenticator) extractAndValidate(r *http.Request) (*JWTClaims, error) {
	if a.baseCtx != nil {
		if err := a.baseCtx.Err(); err != nil {
			return nil, fmt.Errorf("%w: %s", errAuthenticatorContextClosed, err)
		}
	}

	authHeader := r.Header.Get("Authorization")
	if authHeader == "" {
		return nil, errMissingAuthorizationHeader
	}
	parts := strings.SplitN(authHeader, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "bearer") {
		return nil, errInvalidAuthorizationHeader
	}
	raw := parts[1]
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errMissingBearerToken
	}

	if a.validator != nil {
		validated, err := a.validator.ValidateToken(r.Context(), raw)
		if err != nil {
			return nil, fmt.Errorf("validate token: %w", err)
		}
		validatedClaims, ok := validated.(*validator.ValidatedClaims)
		if !ok {
			return nil, errors.New("unexpected validated claims type")
		}
		claims, ok := validatedClaims.CustomClaims.(*JWTClaims)
		if !ok {
			return nil, errors.New("unexpected custom claims type")
		}
		claims.Subject = validatedClaims.RegisteredClaims.Subject
		// Heimdall-minted tokens carry the caller as "principal",
		// not "sub". Anonymous Heimdall pipelines stamp the literal
		// "_anonymous", which must stay unauthenticated rather than become a
		// principal named "_anonymous" on the public/optional-auth routes.
		if strings.TrimSpace(claims.Subject) == "" && claims.Principal != anonymousPrincipal {
			claims.Subject = strings.TrimSpace(claims.Principal)
		}
		if strings.TrimSpace(claims.Subject) == "" {
			return nil, errMissingSubjectClaim
		}
		return claims, nil
	}

	return nil, errValidatorNotConfigured
}

func withValidatorRequestContext(baseCtx context.Context, requestCtx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if requestCtx == nil {
		requestCtx = context.Background()
	}

	ctx := requestCtx
	cancelBase := func() {}
	if baseCtx != nil {
		ctx, cancelBase = context.WithCancel(ctx)
		if err := baseCtx.Err(); err != nil {
			cancelBase()
		} else {
			stop := context.AfterFunc(baseCtx, cancelBase)
			wrappedCancelBase := cancelBase
			cancelBase = func() {
				stop()
				wrappedCancelBase()
			}
		}
	}

	ctx, cancelTimeout := context.WithTimeout(ctx, timeout)
	return ctx, func() {
		cancelBase()
		cancelTimeout()
	}
}

func authFailureCategory(err error) string {
	if err == nil {
		return authCategoryUnknown
	}
	if errors.Is(err, errMissingAuthorizationHeader) {
		return authCategoryMissingAuthorizationHeader
	}
	if errors.Is(err, errInvalidAuthorizationHeader) {
		return authCategoryMalformedAuthorization
	}
	if errors.Is(err, errMissingBearerToken) {
		return authCategoryMissingBearerToken
	}
	if errors.Is(err, errMissingSubjectClaim) {
		return authCategoryMissingSubject
	}
	if errors.Is(err, errAuthenticatorContextClosed) {
		return authCategoryContextClosed
	}
	if errors.Is(err, errValidatorNotConfigured) {
		return authCategoryValidatorNotConfigured
	}
	if errors.Is(err, validator.ErrExcessiveTokenDots) {
		return authCategoryInvalidTokenFormat
	}

	errStr := strings.ToLower(err.Error())
	switch {
	case strings.Contains(errStr, "token is expired"):
		return authCategoryTokenExpired
	case strings.Contains(errStr, "invalid audience"):
		return authCategoryInvalidAudience
	case strings.Contains(errStr, "invalid issuer"):
		return authCategoryInvalidIssuer
	case strings.Contains(errStr, "invalid token format") || strings.Contains(errStr, "excessive dots"):
		return authCategoryInvalidTokenFormat
	case strings.Contains(errStr, "signature") || strings.Contains(errStr, "verification"):
		return authCategoryInvalidSignature
	default:
		return authCategoryTokenValidationFailed
	}
}

// ContextWithPrincipal stores the principal in the context.
func ContextWithPrincipal(ctx context.Context, p *models.Principal) context.Context {
	return context.WithValue(ctx, principalKey, p)
}

// PrincipalFromContext retrieves the principal from the context.
// Returns nil if no principal is present.
func PrincipalFromContext(ctx context.Context) *models.Principal {
	p, _ := ctx.Value(principalKey).(*models.Principal)
	return p
}

// jsonError writes a JSON {"error":"..."} response with the given status,
// matching the error shape used by all other API handlers.
func jsonError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Error string `json:"error"`
	}{Error: msg})
}
