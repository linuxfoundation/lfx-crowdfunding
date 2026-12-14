<!-- Copyright The Linux Foundation and each contributor to LFX. -->
<!-- SPDX-License-Identifier: MIT -->

# Authentication Architecture

---

This document describes the **target** authentication design for the Crowdfunding (CF) platform and how
**LFX Self Serve** and the **Reimbursement Service** authenticate to CF backend APIs.
It is written for architecture review. Scope is limited to **authentication only**; business logic
and data flows are out of scope.

---

## Design Rules

These rules, set at the architecture review, constrain every decision in this document:

1. **Two scopes, one resource server.** `access:me` for user-issued tokens; `access:manage` for
   M2M tokens. Both validate against the single `lfx_crowdfunding_api` resource server.
2. **A route serves exactly one scope — never both.** If an operation is needed by both a user and
   a machine, it is split into two distinct routes (one under `/crowdfunding/me/*`, one under `/crowdfunding/internal/*`).
   No single endpoint accepts both `access:me` and `access:manage`.
3. **User-facing routes carry identity in the token.** No identity header. The acting user is the
   **custom** `username` claim (`https://sso.linuxfoundation.org/claims/username`, added via an
   Auth0 Action). This is why Self Serve forwards the user's own access token rather than an M2M token.
4. **Object-level authorization lives in the resource server, not the token.** A valid `access:me`
   token proves *who* you are; the CF API still checks *whether you own* the object you are touching.

---

## Actors & Trust Boundaries

| Actor | Type | Notes |
|---|---|---|
| **Browser** | Untrusted client | Receives the access token only as an HTTP-only cookie — never exposed to client-side JavaScript |
| **CF Nuxt BFF** | Trusted server | Holds tokens in HTTP-only cookies; proxies requests to CF API |
| **CF Go API** (`initiatives-api`) | Trusted server | Validates JWTs; the protected resource server |
| **Auth0** | Identity provider | Issues all tokens; hosts JWKS endpoint. Tenant: `linuxfoundation-{dev,staging}.auth0.com` (dev/staging), `sso.linuxfoundation.org` (prod) |
| **LFX Self Serve Express BFF** | Trusted server | Forwards the user's LFX v2 access token to CF through the platform API gateway (Heimdall) |
| **Reimbursement Service** | Trusted server | M2M caller; uses `access:manage` scope for privileged routes |

**Key principle:** the access token is never exposed to client-side JavaScript. In CF it is stored
as an HTTP-only cookie (`auth_oidc_token`) the browser cannot read; in Self Serve it is held in the
server-side session. Both BFFs attach it on the server when making upstream API calls, so it is
never readable by page scripts or third parties.

---

## Overview

```mermaid
graph TD
    Browser([Browser])
    CFBFF["CF Nuxt BFF\n(server)"]
    CFAPI["CF Go API\n(initiatives-api)"]
    SSBFF["Self Serve\nExpress BFF\n(server)"]
    Reimburse["Reimbursement\nService"]
    Auth0(["Auth0\n(tenant varies by env)"])

    Browser -->|"PKCE auth code flow\n(redirect)"| Auth0
    Auth0 -->|"auth code"| Browser
    Browser -->|"/auth/callback\ncode + state"| CFBFF
    CFBFF -->|"confidential client\ncode exchange"| Auth0
    Auth0 -->|"access token + refresh token\n(access:me scope)"| CFBFF
    CFBFF -->|"HTTP-only cookies"| Browser
    Browser -->|"request + session cookie"| CFBFF
    CFBFF -->|"Bearer user-issued access token\n(access:me scope)"| CFAPI

    SSBFF -->|"Bearer LFX v2 user token\nvia Heimdall (lfx-api)"| CFAPI

    Reimburse -->|"client_credentials grant\nM2M_CLIENT_ID/SECRET\naudience: CF API audience\naccess:manage scope"| Auth0
    Auth0 -->|"M2M access token\n(access:manage scope, cached ~24h)"| Reimburse
    Reimburse -->|"Bearer M2M token\nGET /crowdfunding/initiatives/{slug}/owner-info\n(access:manage scope)"| CFAPI

    Auth0 -->|"JWKS (RS256)"| CFAPI
```

---

## Two Scopes, One Resource Server

The CF API uses a single Auth0 resource server (`lfx_crowdfunding_api`) with two scopes that gate
access to different route classes.

The audience is environment-specific:

| Environment | Audience |
|---|---|
| dev | `https://crowdfunding-api.dev.lfx.dev` |
| staging | `https://crowdfunding-api.staging.lfx.dev` |
| prod | `https://crowdfunding-api.linuxfoundation.org` |

The CF backend no longer validates Auth0 tokens itself: the gateway (Heimdall) validates them and
forwards a Heimdall-minted JWT, which is the only kind the backend accepts (see
[Configuration Reference](#cf-backend-initiatives-api)). Diagrams in this doc use
`{CF audience}` as shorthand.

| Scope | Issued to | Route class | Identity source |
|---|---|---|---|
| `access:me` | Users (via interactive login) | `/crowdfunding/me/*` — everything a user does on their own data (initiatives, donations, subscriptions, payment methods) | `https://sso.linuxfoundation.org/claims/username` JWT claim |
| `access:manage` | M2M clients (client_credentials) | M2M endpoints (e.g. `GET /crowdfunding/initiatives/{slug}/owner-info`, `GET /crowdfunding/initiatives/{id}/beneficiaries`) — machine-to-machine, no user context (Reimbursement Service) | `sub` claim (Auth0 M2M client subject; no user identity) |

The scope itself is the access control gate; no client ID allowlist is needed.

> **Identity claims.** The access token carries **only the username** (a custom claim, needed on
> every request for the owner check). All other profile fields — email, given/family name, avatar —
> are **not** put on the token; CF fetches them from Auth0 **`/userinfo`** at login sync
> (see [User Profile Sync](#user-profile-sync)).

> **Note on user-facing writes.** Creating, editing, donating to, and subscribing to initiatives
> are **user** actions and live under `access:me`, not `access:manage`. `access:manage` is reserved
> for genuine machine-to-machine traffic with no logged-in user — the Reimbursement Service
> (see Flow 3).

---

## Flow 1 — CF End-User Authentication (Nuxt BFF)

The CF Nuxt BFF acts as an OAuth2 confidential client. All token handling is server-side.
The browser participates in the authorization code flow but never receives an access token.

### 1.1 Login

```mermaid
sequenceDiagram
    actor User as Browser
    participant BFF as CF Nuxt BFF
    participant Auth0

    User->>BFF: GET /api/auth/login
    BFF->>BFF: generate state + PKCE verifier/challenge (S256)
    BFF->>User: Set-Cookie: auth_pkce (HTTP-only, 15 min)<br/>Redirect → Auth0 /authorize<br/>scope: openid profile email offline_access access:me<br/>audience: {CF audience}<br/>code_challenge, code_challenge_method=S256
    User->>Auth0: follow redirect (login UI)
    Auth0->>User: auth code + state (redirect to /auth/callback)
```

The `access:me` scope **must** be in the authorization request — otherwise the resulting access
token will not carry it and the CF API will reject every protected call with 403. (Self Serve does
not request a CF-audience token; it goes through Heimdall — see Flow 2.)

### 1.2 Callback & Token Storage

```mermaid
sequenceDiagram
    actor User as Browser
    participant BFF as CF Nuxt BFF
    participant Auth0

    User->>BFF: GET /auth/callback?code=…&state=…
    BFF->>BFF: validate state == auth_pkce cookie
    BFF->>Auth0: authorizationCodeGrant<br/>client_id, client_secret (confidential),<br/>code, code_verifier
    Auth0->>BFF: access token + refresh token + id token
    BFF->>User: Set-Cookie: auth_oidc_token (access token, HTTP-only)<br/>Set-Cookie: auth_refresh_token (30-day, HTTP-only)<br/>Set-Cookie: auth_user_profile (display claims only, encrypted)<br/>Redirect → app
```

Cookie details:
- `auth_oidc_token` — the Auth0 access token (`access:me` scope) forwarded to the CF Go API as a Bearer token
- `auth_refresh_token` — used to silently refresh; 30-day TTL
- `auth_user_profile` — base64 JSON of display claims (name, email, username), encrypted like the token cookies; **for display only, never for authorization**
- All cookies: `httpOnly: true`, `secure` (non-local), `sameSite: lax`, and **host-only** (no `Domain` attribute), so they are never sent to sibling hosts under a shared parent domain
- In deployed environments every cookie name carries the **`__Host-` prefix** (`__Host-auth_oidc_token`, `__Host-auth_pkce`, …; the names in this document are the unprefixed forms). Browsers only accept a `__Host-` cookie that is `Secure`, has `Path=/` and has no `Domain`, so a sibling host under the shared parent domain cannot plant a same-named cookie (cookie tossing / session fixation). Local http development keeps the bare names because the prefix needs `Secure`. The same applies to the GitHub connect cookies (`github_oauth_state`, `github_redirect_to`, `github_oauth_token`)
- All of these cookies, including the login state (`auth_pkce`, `auth_redirect_to`) and the GitHub connect cookies, are **AES-256-GCM encrypted** (`v1.` prefix, key derived with HKDF from `NUXT_AUTH0_CLIENT_SECRET`) by `server/utils/auth-cookies.ts`. The cookie name is authenticated together with the value, so a value only decrypts in the cookie it was issued for. A leaked cookie value cannot be used directly as a Bearer token; the BFF decrypts it before forwarding. Plaintext, tampered or misplaced cookies are treated as missing. Rotating the client secret logs everyone out.
- Limitation: the cookie is still a bearer credential for the BFF. A party that obtains an encrypted cookie value and can send it to the crowdfunding host itself could still replay it. Closing that needs a server-side session store.

### 1.3 Authenticated API Call

```mermaid
sequenceDiagram
    actor User as Browser
    participant BFF as CF Nuxt BFF
    participant API as CF Go API
    participant Auth0

    User->>BFF: Request + session cookie (auth_oidc_token)
    BFF->>BFF: backend-fetch.ts reads auth_oidc_token cookie
    BFF->>API: HTTP request<br/>Authorization: Bearer {access token}
    API->>Auth0: fetch JWKS (cached 5 min)
    API->>API: validate: RS256 sig · issuer · audience · expiry
    API->>API: check access:me scope present → proceed
    API->>API: build Principal<br/>Username ← https://sso.linuxfoundation.org/claims/username
    API->>BFF: 200 response
    BFF->>User: response
```

### 1.4 Token Refresh

`POST /api/auth/refresh` calls `refreshTokenGrant` with the stored refresh token and sets a fresh
`auth_oidc_token`. If Auth0 returns a new refresh token (rotation), `auth_refresh_token` is updated
too; otherwise the existing one is kept. On any failure all auth cookies are cleared and the client
receives 401 (forcing a new login).

---

## Flow 2 — Self Serve → CF API (User Token via Heimdall)

Self Serve forwards the **user's own LFX v2 access token** (`req.bearerToken`, from its primary LFX
One login) to CF through the platform API gateway at `lfx-api.<domain>`, like every other SS module.
There is no second Auth0 token, no M2M credential and no identity header. Heimdall validates the
token, applies the route's configured authorization, and forwards a Heimdall-minted JWT to CF,
the only kind of token CF accepts (#311). Self-scoped `/crowdfunding/me/*`
routes use `allow_all` and rely on CF scoping the query to the caller's principal; manager routes on
an initiative or entity use `openfga_check` (see [`12`](../backend/docs/rewrite/12-fga-authorization-model.md)).

Impersonation is handled entirely on the Self Serve side: under Admin Mode `req.bearerToken` is the
impersonated user's token, and SS blocks mutating crowdfunding routes during impersonation.

```mermaid
sequenceDiagram
    actor User as Browser
    participant SSBFF as Self Serve Express BFF
    participant GW as Heimdall (lfx-api)
    participant API as CF Go API

    User->>SSBFF: XHR /api/crowdfunding/... + OIDC session cookie
    SSBFF->>GW: /crowdfunding/…<br/>Authorization: Bearer {LFX v2 user access token}
    GW->>GW: validate token · route authorizer<br/>(allow_all or openfga_check)
    GW->>API: forward with Heimdall-minted JWT<br/>(aud: lfx-crowdfunding-backend, principal: LF username)
    API->>API: validate Heimdall JWT · Principal.Username ← principal claim
    API->>GW: 200 response
    GW->>SSBFF: 200 response
    SSBFF->>User: response
```

> **History.** SS previously ran a silent second `authorization_code` flow for the CF audience
> (`/crowdfunding/callback`, `CROWDFUNDING_API_AUDIENCE`, `CROWDFUNDING_REDIRECT_URI`). It was
> removed in lfx-self-serve#3158 once CF moved behind Heimdall; leftover config was cleaned up in
> lfx-self-serve#3161.

---

## Flow 3 — Reimbursement Service → CF API (M2M)

The Reimbursement Service is a machine-to-machine caller. When processing mentorship
reimbursements, it reads CF data for **mentorship-type initiatives** — specifically the initiative
**owner** and its **beneficiaries (the selected mentees)** — to attribute and validate
reimbursement requests.

There is no logged-in user in this flow, so the user-token pattern does not apply. Reimbursement
authenticates as itself via the **Auth0 client credentials grant** (`client_id` / `client_secret`)
with the `access:manage` scope, and calls a dedicated M2M endpoint on the CF API. The access is **read-only**.

### 3.1 Implemented Endpoints

```
GET /crowdfunding/initiatives/{slug}/owner-info
  Authorization: Bearer {M2M token, access:manage}

  200 →
  {
    "email": "…",
    "name":  "…"
  }
```

Returns the email address and display name of the initiative owner. No status filter is applied —
the endpoint works for initiatives in any status. Used by the Reimbursement Service to resolve
the owner contact for expense and beneficiary notifications.

```
GET /crowdfunding/initiatives/{id}/beneficiaries
  Authorization: Bearer {M2M token, access:manage}

  200 →
  {
    "data": [
      { "email": "…" }
    ]
  }
```

Returns the distinct, lower-cased email addresses of the initiative's current beneficiaries
(an empty `data` array when it has none). `{id}` is the initiative UUID returned by
`published-list`; a non-UUID or unknown id returns 404. No status filter is applied. Used by
the Reimbursement Service to confirm an expense submitter belongs to the tagged initiative
before emailing its owner for approval.

### 3.2 Token Acquisition

```mermaid
sequenceDiagram
    participant RS as Reimbursement Service
    participant Auth0

    Note over RS: On first CF call (or after token expiry)
    RS->>Auth0: POST /oauth/token<br/>grant_type: client_credentials<br/>client_id: M2M_CLIENT_ID<br/>client_secret: M2M_CLIENT_SECRET<br/>audience: {CF audience}<br/>scope: access:manage
    Auth0->>RS: M2M access token (~24h TTL, access:manage scope)
    RS->>RS: cache token (refresh 5 min before expiry)
```

### 3.3 Internal API Call

```mermaid
sequenceDiagram
    participant RS as Reimbursement Service
    participant API as CF Go API
    participant Auth0

    RS->>API: GET /crowdfunding/initiatives/{slug}/owner-info<br/>Authorization: Bearer {M2M token}
    API->>Auth0: fetch JWKS (cached)
    API->>API: validate JWT: RS256 · issuer · audience · expiry
    API->>API: check access:manage scope present → proceed
    API->>API: no owner check (no user context on M2M routes)
    API->>RS: 200 — {email, name} of initiative owner
```

---

## User Profile Sync

CF needs the user's email, given/family name, and avatar (e.g. for donation display, sponsor
avatars, Stripe). These profile fields are **not** placed on the access token — only the username
is. CF fetches them from **Auth0 `/userinfo`** on **login sync** (the `PATCH /crowdfunding/me` call at
sign-in) and persists them to the `users` table. CF reads profile data from the `users` table
thereafter, so behavior is deterministic: a user who never completed sync has no row, and
user-scoped writes fail cleanly.

The `/userinfo` call is made by the **Go API** (not Nuxt) using the user's access token — Nuxt only
ever forwards the access token. Detailed design and implementation are owned by the sync handler
work; this document covers only the authentication boundary.

---

## Go API Authorization Decision Tree

The same `JWTAuthenticator.Middleware` handles all token types. After JWT validation, route class
and scope determine what happens next:

```mermaid
flowchart TD
    A[Request arrives] --> B{"public route?<br/>GET /crowdfunding/statistics*<br/>GET /crowdfunding/initiatives<br/>webhook / healthz"}
    B -- yes --> PUB["handle — no auth"]
    B -- no --> C{"optional auth?<br/>GET /crowdfunding/initiatives/{id}"}
    C -- "yes, no token" --> OPT["handle — no principal"]
    C -- "yes, valid token" --> D
    C -- no --> D

    D{"local dev bypass?"}
    D -- yes --> E["inject mock Principal<br/>(satisfies the route's scope,<br/>mock username)"]
    D -- no --> F{"validate Bearer token<br/>RS256 · issuer · audience · expiry"}
    F -- "invalid or missing" --> G[401]
    F -- valid --> H{"route class"}

    H -- "/crowdfunding/me/*" --> I{"access:me scope present?"}
    I -- no --> J[403]
    I -- "yes, caller-scoped<br/>(profile, collections, create,<br/>own donations/subscriptions)" --> K["handle — keyed to Principal.Username"]
    I -- "yes, owns-resource op<br/>(GET/PATCH/DELETE<br/>/crowdfunding/initiatives/{id})" --> L{"owner check:<br/>initiative.owner_id ==<br/>users.id for Principal.Username?"}
    L -- no --> M[403]
    L -- yes --> N[handle]

    H -- "M2M route\n(/crowdfunding/initiatives/{slug}/owner-info)" --> O{"access:manage scope present?"}
    O -- no --> P[403]
    O -- yes --> Q["handle — no owner check<br/>(no user context)"]
```

---

## Route Authentication Tiers

User-scoped operations live under `/crowdfunding/me/*` and machine operations are M2M-scoped endpoints, so each
route belongs to exactly one scope (Design Rule 2).

The two `access:me` rows below are the **same scope** — they differ only in whether an additional
owner check runs after the scope is validated.

| Tier | Routes | Auth mechanism |
|---|---|---|
| **No auth** | `GET /livez`, `/healthz`, `/readyz` | None |
| **No auth** | `POST /crowdfunding/stripe/webhook` | Stripe HMAC signature (separate from JWT) |
| **No auth** | `GET /crowdfunding/statistics*`, `GET /crowdfunding/initiatives`, `GET /crowdfunding/initiatives/{id}/transactions` | None — fully public data |
| **Optional auth** | `GET /crowdfunding/initiatives/{id}` | `OptionalMiddleware` — attaches Principal if a valid Bearer is present; never rejects. Lets approvers view unpublished initiatives. |
| **`access:me`** (caller-scoped) | `PATCH /crowdfunding/me` (profile sync), `GET /crowdfunding/me/initiatives` (caller's own), `GET /crowdfunding/me/donations`, `GET /crowdfunding/me/donations/stats`, `GET /crowdfunding/me/subscriptions`, `GET /crowdfunding/me/payment-account`, `POST /crowdfunding/me/setup-intent`, `POST /crowdfunding/me/payment-method`, `DELETE /crowdfunding/me/payment-method`, `POST /crowdfunding/me/initiatives` (create — owner is always the caller), `POST /crowdfunding/me/initiatives/{id}/donations`, `POST /crowdfunding/me/initiatives/{id}/subscriptions`, `GET /crowdfunding/me/initiatives/{id}/donations`, `GET /crowdfunding/me/initiatives/{id}/subscriptions`, `POST /crowdfunding/me/presigned-url`, `GET /crowdfunding/me/org-logos`, `GET /crowdfunding/me/approver` | `Middleware` — 401 on missing/invalid token; 403 if `access:me` absent. The operation is keyed to the caller's `username` (collections filtered to the caller; donations/subscriptions recorded under the caller). No initiative-ownership check. |
| **`access:me` + owner check** | `DELETE /crowdfunding/me/subscriptions/{id}` | As above, plus a DB lookup that the caller owns the resource. 403 if not owned. |
| **`access:me` + writer** | `GET /crowdfunding/initiatives/{id}/manage`, `GET /crowdfunding/initiatives/{id}/manage/transactions`, `PATCH /crowdfunding/initiatives/{id}`, `DELETE /crowdfunding/initiatives/{id}`, announcement `POST`/`PUT`/`DELETE` under `/crowdfunding/initiatives/{id}/announcements` | Heimdall `openfga_check writer` on `crowdfunding_initiative:{id}` (403 on deny, 502 on FGA outage), plus the service-side `canManage` check (creator, or writer on the attributed entity; 404 for non-writers, 503 on resolver outage). `{id}` must be a UUID: there is no slug resolver, so callers resolve a slug with `GET /crowdfunding/initiatives/slug-to-uid/{slug}` first (404 if unknown). A slug or unknown UUID gets the same 403 as a non-writer: a 403 means "doesn't exist" or "not a writer", and we intentionally don't distinguish them (#363). |
| **`access:me` + owner** | `PUT /crowdfunding/initiatives/{id}/attribution` | Heimdall: a `deny_all` guard on the body shape, `openfga_check owner` on `crowdfunding_initiative:{id}`, then `auditor` on `b2b_org:{entity_uid}` or `auditor_guard` on `project:{entity_uid}` from the body (none for `personal`); 403 on deny. Service: creator check (403 for a writer, 404 for anyone else), `submitted`-only (400), and the same affiliation check (403 on miss, 503 on outage). |
| **`access:me` + writer on parent** | `GET /crowdfunding/organizations/{uid}/initiatives`, `GET /crowdfunding/projects/{uid}/initiatives` | Heimdall `openfga_check` — `writer` on `b2b_org:{uid}`, `writer_guard` on `project:{uid}` (403 on deny, 502 on outage); this rule always enforces the check, even with `openfga.enabled: false`, and lowercases the project uid so it matches the canonical tuple object. No service-side check (platform rule: the gateway JWT is the authorization). Returns every status attributed to that entity, `private, no-store`. |
| **`access:me` + auditor on org** | `GET /crowdfunding/organizations/{uid}/donations` | Heimdall `openfga_check` — `auditor` on `b2b_org:{uid}` (403 on deny, 502 on outage), so everyone who can view the company in the Org lens sees its donations; always enforced, even with `openfga.enabled: false`, because rows carry donor emails. No service-side check. `private, no-store`. |
| **`access:manage`** | `GET /crowdfunding/initiatives/{slug}/owner-info` (Reimbursement Service: initiative owner email + name), `GET /crowdfunding/initiatives/{id}/beneficiaries` (Reimbursement Service: current beneficiary emails) | `Middleware` — 403 if `access:manage` absent. No owner check (no user context). |

> **Approval routes.** Initiative approval (`process-approval`), offline org donations
> (`/crowdfunding/offline-donations`, #464) and ledger adjustments (`/crowdfunding/ledger-adjustments`,
> #489) are gated by the `ALLOWED_APPROVERS`
> username list at the handler level. Approvers are real users, so this stays under `access:me`;
> the approver list is an additional handler-level authorization check, independent of scope.

---

## Auth0 Terraform

### Resource server scopes

The `lfx_crowdfunding_api` resource server defines two scopes:

```hcl
resource "auth0_resource_server_scopes" "lfx_crowdfunding_api" {
  resource_server_identifier = auth0_resource_server.lfx_crowdfunding_api.identifier

  scopes {
    name        = "access:me"
    description = "Access LFX Crowdfunding API as an authenticated user (me-style endpoints)"
  }

  scopes {
    name        = "access:manage"
    description = "Privileged access to LFX Crowdfunding API (M2M, service-to-service)"
  }
}
```

### Client grants

`lfx_crowdfunding_api` uses `user { policy = "allow_all" }`, so single-audience user-facing clients
need **no** client grant — `access:me` is consented when the user logs in interactively.

**CF frontend (Nuxt BFF)** — no client grant. Logs in with the CF audience as its primary
`audience` parameter and forwards `req.bearerToken` directly to CF.

**Self Serve** — no client grant and no extra callback. SS forwards its primary LFX v2 token
through Heimdall (see Flow 2).

**Reimbursement Service** — the only M2M client grant, for `access:manage` access:

```hcl
resource "auth0_client_grant" "reimbursement_crowdfunding" {
  client_id  = auth0_client.m2m_clients["Reimbursement Service"].id
  audience   = auth0_resource_server.lfx_crowdfunding_api.identifier
  scopes     = ["access:manage"]
  depends_on = [auth0_resource_server_scopes.lfx_crowdfunding_api]
}
```

The Reimbursement Service client authenticates with **`client_id` / `client_secret`** (the service
is an existing Lambda already using client-secret auth, so it moves onto its own dedicated CF client
without new code). The secret is generated in Auth0; because the service runs in a separate AWS
account, it is provided via the service's own deployment secrets (see Configuration Reference)
rather than the LFX secrets-distribution pipeline.

---

## Configuration Reference

### CF Backend (`initiatives-api`)

| Env var | Purpose | Example values |
|---|---|---|
| `HEIMDALL_JWKS_URL` | Heimdall JWKS endpoint | `http://lfx-platform-heimdall.lfx.svc.cluster.local:4457/.well-known/jwks` |
| `HEIMDALL_JWT_ISSUER` | Expected `iss` claim | `heimdall` |
| `HEIMDALL_JWT_AUDIENCE` | Expected `aud` claim (the chart's `app.audience`) | `lfx-crowdfunding-backend` |
| `ALLOW_MOCK_LOCAL_PRINCIPAL_BYPASS` | Local-dev safety gate — must be `true` to permit `DISABLED_MOCK_LOCAL_PRINCIPAL`. Does nothing on its own. | not set in deployed envs |
| `DISABLED_MOCK_LOCAL_PRINCIPAL` | Local-dev only: when set (and the gate above is `true`), skips JWKS and injects this static mock Principal. Mutually exclusive with `HEIMDALL_JWKS_URL`. | not set in deployed envs |

### CF Frontend (Nuxt BFF)

| Env var | Purpose |
|---|---|
| `NUXT_PUBLIC_AUTH0_DOMAIN` | Auth0 tenant (e.g. `https://linuxfoundation-staging.auth0.com`, `https://sso.linuxfoundation.org`) |
| `NUXT_PUBLIC_AUTH0_CLIENT_ID` | SPA / BFF client ID |
| `NUXT_AUTH0_CLIENT_SECRET` | Client secret (server-only; confidential client) |
| `NUXT_PUBLIC_AUTH0_AUDIENCE` | Token audience (e.g. `https://crowdfunding-api.staging.lfx.dev`) |
| `NUXT_PUBLIC_AUTH0_REDIRECT_URI` | OAuth2 callback URL |
| `NUXT_API_BASE_URL` | CF Go API base URL (server-internal, default `http://localhost:8080`) |

### LFX Self Serve (Express BFF)

No CF-specific credentials. SS forwards the user's LFX v2 token (`req.bearerToken`) through Heimdall.

| Env var | Purpose | Example value (staging) |
|---|---|---|
| `CROWDFUNDING_API_BASE_URL` | Platform API gateway base URL that fronts CF | `https://lfx-api.staging.v2.cluster.linuxfound.info` |

### Reimbursement Service

The Reimbursement Service needs the following inputs to mint an M2M token and call CF. It is a
Serverless/Lambda app in a separate AWS account, so it reads these from its **own GitHub Actions
secrets** (the credential is copied there from Auth0); it is not wired into the LFX
secrets-distribution pipeline. Exact env-var names are owned by that repo.

| Input | Value |
|---|---|
| Auth0 M2M client ID | the `Reimbursement Service` Auth0 client (auth0-terraform) |
| Auth0 M2M client secret | the client's secret (`client_id` / `client_secret` auth) |
| Auth0 token endpoint | dev/staging: `https://linuxfoundation-{dev,staging}.auth0.com/oauth/token`<br/>prod: `https://sso.linuxfoundation.org/oauth/token` |
| CF API audience | `https://crowdfunding-api.{dev,staging}.lfx.dev` / `https://crowdfunding-api.linuxfoundation.org` (scope `access:manage`) |
| CF API base URL | same as audience (e.g. `https://crowdfunding-api.staging.lfx.dev`) |

---

## Known Deviations & Future Direction

This design is a deliberate, scoped-for-launch choice. Two points an architecture reviewer should
note:

**CF sits outside the platform API gateway (Heimdall).** Every other LFX v2 service is fronted by
Heimdall, which normalizes authentication centrally. CF instead validates JWTs and enforces scopes
itself. This is the reason `access:manage` and the owner check exist in CF code rather than at the
gateway. Adding Heimdall later would normalize both user and M2M tokens through the platform gateway
and is the expected long-term direction; the scope-based design here does not block that migration.

**Object-level authorization is hand-rolled, not OpenFGA.** The owner check (`initiative.owner_id ==
caller`) is a direct DB lookup. This is sufficient for single-owner initiatives at launch. The
platform standard for fine-grained access control is OpenFGA, which would also enable richer rules
(e.g. *"maintainers of the linked project may also manage this initiative"* or multi-owner/admin
initiatives). OpenFGA is the idiomatic path if/when ownership rules grow beyond a single owner. Not
in scope now.

---

## Related Documents

- [`08-self-serve-auth.md`](../backend/docs/rewrite/08-self-serve-auth.md) — Self Serve integration rationale
- [`04-target-architecture.md`](../backend/docs/rewrite/04-target-architecture.md) — overall target architecture including Auth0 tenant topology
