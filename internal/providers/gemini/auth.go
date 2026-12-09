package gemini

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// This grant is for an application's own Google-approved Desktop client, not
// a Web client, another application's OAuth identity, or a Gemini API key.
// Protocol reference: earendil-works/pi#12614, revision 5365e773.
const (
	authAuthorizeURL  = "https://accounts.google.com/o/oauth2/v2/auth"
	authTokenURL      = "https://oauth2.googleapis.com/token"
	authQuotaScope    = "https://www.googleapis.com/auth/generative-language.peruserquota"
	authScopes        = "openid email profile " + authQuotaScope
	OAuthCallbackPath = "/oauth2callback"
	OAuthTermsURL     = "https://ai.google.dev/gemini-api/terms#unpaid-services"
	OAuthFlowTTL      = 10 * time.Minute
)

var (
	ErrReauthRequired    = errors.New("Gemini OAuth: sign in with Google again")
	ErrOAuthUnconfigured = errors.New("Gemini OAuth: configure your own Google-approved Desktop OAuth client ID and secret")
)

// OAuthConfig is server-only client registration, not an operator-supplied token URL.
// Keeping Google endpoints fixed ensures private keys, codes and refresh tokens
// cannot be redirected by model routing, request rules or a pasted callback.
type OAuthConfig struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"-"`
}

func (c OAuthConfig) Ready() bool {
	return strings.TrimSpace(c.ClientID) != "" && strings.TrimSpace(c.ClientSecret) != ""
}

// OAuthCredential is persisted in dedicated private account columns, never a
// public JSON representation. DPoPKey is the bound private P-256 JWK; nonce,
// key and rotated refresh token are one credential. Inference uses only the
// access token in a normal Bearer header, never the JWK or a DPoP proof.
type OAuthCredential struct {
	AccessToken  string    `json:"-"`
	RefreshToken string    `json:"-"`
	ExpiresAt    time.Time `json:"expires_at"`
	DPoPKey      string    `json:"-"`
	DPoPNonce    string    `json:"-"`
}

// OAuthFlow is process-local and single-use. It must not be copied.
type OAuthFlow struct {
	AuthURL         string    `json:"auth_url"`
	State           string    `json:"-"`
	RedirectURI     string    `json:"redirect_uri"`
	ExpiresAt       time.Time `json:"expires_at"`
	cfg             OAuthConfig
	nonce, verifier string
	key             *ecdsa.PrivateKey
	used            atomic.Bool
}

// BeginOAuth prepares a Google Desktop grant for the caller's loopback
// callback listener, or for manual completion by pasting its full redirect URL.
func BeginOAuth(cfg OAuthConfig, redirectURI string) (*OAuthFlow, error) {
	if !cfg.Ready() {
		return nil, ErrOAuthUnconfigured
	}
	// The entire redirect, including the absence of userinfo, query and
	// fragments, must equal the canonical desktop loopback URI.
	port := strings.TrimSuffix(strings.TrimPrefix(redirectURI, "http://127.0.0.1:"), OAuthCallbackPath)
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 || redirectURI != "http://127.0.0.1:"+strconv.FormatUint(n, 10)+OAuthCallbackPath {
		return nil, errors.New("Gemini OAuth: use http://127.0.0.1:<port>/oauth2callback")
	}
	key, err := newAuthKey()
	if err != nil {
		return nil, err
	}
	flow := &OAuthFlow{cfg: cfg, key: key, RedirectURI: redirectURI, State: oauthRandom(32), nonce: oauthRandom(32), verifier: oauthRandom(32), ExpiresAt: time.Now().Add(OAuthFlowTTL)}
	q := url.Values{"client_id": {cfg.ClientID}, "redirect_uri": {redirectURI}, "response_type": {"code"}, "scope": {authScopes}, "code_challenge": {oauthDigest(flow.verifier)}, "code_challenge_method": {"S256"}, "state": {flow.State}, "nonce": {flow.nonce}}
	flow.AuthURL = authAuthorizeURL + "?" + q.Encode()
	return flow, nil
}

// Exchange consumes a valid callback before the first upstream request. A
// transient failure cannot safely replay a Google authorization code. A pasted
// URL with the wrong redirect/state does not consume the real user's flow.
func (f *OAuthFlow) Exchange(ctx context.Context, client *http.Client, callbackURL string) (OAuthCredential, error) {
	var empty OAuthCredential
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	code, err := f.claimCallback(callbackURL)
	if err != nil {
		return empty, err
	}
	// Google requires the *decoded* code hash as the exchange jti. A normal
	// random refresh jti would burn the code. Do not replay a failed exchange.
	result, err := postOAuth(ctx, client, f.cfg, f.key, authProofClaims{JTI: oauthDigest(code)}, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {f.verifier}, "redirect_uri": {f.RedirectURI}})
	if err != nil {
		return empty, err
	}
	if result.status != http.StatusOK || result.body.Error != "" {
		return empty, result.failure("sign-in")
	}
	if result.body.Access == "" || result.body.Refresh == "" {
		return empty, errors.New("Gemini OAuth: Google did not return the required access and refresh tokens")
	}
	if !slices.Contains(strings.Fields(result.body.Scope), authQuotaScope) {
		return empty, errors.New("Gemini OAuth: Google did not grant AI Ultra quota scope")
	}
	if err := validateEndpointIDToken(result.body.IDToken, f.cfg.ClientID, f.nonce); err != nil {
		return empty, err
	}
	expires, err := result.expiry()
	if err != nil {
		return empty, err
	}
	private, err := encodeAuthKey(f.key)
	if err != nil {
		return empty, err
	}
	// Exchange and refresh nonces are distinct: never carry the exchange
	// response's DPoP-Nonce into the first refresh. Do not persist the ID token.
	return OAuthCredential{AccessToken: result.body.Access, RefreshToken: result.body.Refresh, ExpiresAt: expires, DPoPKey: private}, nil
}

func (f *OAuthFlow) claimCallback(callbackURL string) (string, error) {
	if f == nil || !time.Now().Before(f.ExpiresAt) {
		return "", errors.New("Gemini OAuth: sign-in session expired")
	}
	address, query, ok := strings.Cut(strings.TrimSpace(callbackURL), "?")
	if !ok || address != f.RedirectURI || strings.Contains(query, "#") {
		return "", errors.New("Gemini OAuth: invalid callback URL")
	}
	q, err := url.ParseQuery(query)
	if err != nil || len(q["state"]) != 1 || subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(f.State)) != 1 {
		return "", errors.New("Gemini OAuth: callback state mismatch")
	}
	if len(q["error"]) > 1 || len(q["code"]) > 1 || (q.Get("error") != "" && q.Get("code") != "") || (q.Get("error") == "" && q.Get("code") == "") {
		return "", errors.New("Gemini OAuth: invalid authorization callback")
	}
	if !f.used.CompareAndSwap(false, true) {
		return "", errors.New("Gemini OAuth: sign-in session already used")
	}
	if result := q.Get("error"); result != "" {
		if result == "access_denied" {
			return "", errors.New("Gemini OAuth: sign-in was canceled")
		}
		return "", errors.New("Gemini OAuth: Google did not authorize sign-in")
	}
	return q.Get("code"), nil
}

// RefreshOAuth returns a complete replacement credential. It handles at most
// one nonce challenge and one server-clock challenge, in either order, and
// never retries a transport error, invalid grant, general 4xx or 5xx.
func RefreshOAuth(ctx context.Context, client *http.Client, cfg OAuthConfig, cred OAuthCredential) (OAuthCredential, error) {
	var empty OAuthCredential
	if !cfg.Ready() {
		return empty, ErrOAuthUnconfigured
	}
	if cred.RefreshToken == "" {
		return empty, ErrReauthRequired
	}
	key, err := decodeAuthKey(cred.DPoPKey)
	if err != nil {
		return empty, ErrReauthRequired
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {cred.RefreshToken}}
	attempt := refreshAttempt{nonce: cred.DPoPNonce}
	for {
		claims := authProofClaims{JTI: oauthRandom(24), Nonce: attempt.nonce, IAT: attempt.serverTime}
		result, err := postOAuth(ctx, client, cfg, key, claims, form)
		if err != nil {
			return empty, err
		}
		if result.status == http.StatusOK && result.body.Error == "" {
			return result.refreshCredential(cred, attempt.nonce)
		}
		if result.status >= 400 && result.status < 500 && (result.body.Error == "invalid_grant" || result.body.Error == "unauthorized_client") {
			return empty, fmt.Errorf("%w (%s)", ErrReauthRequired, result.body.Error)
		}
		if !attempt.applyChallenge(result) {
			return empty, result.failure("refresh")
		}
	}
}

type refreshAttempt struct {
	nonce                      string
	serverTime                 int64
	retriedNonce, retriedClock bool
}

func (a *refreshAttempt) applyChallenge(result oauthReply) bool {
	// Only an explicit Google OAuth rejection can trigger these retries.
	if result.status != http.StatusBadRequest && result.status != http.StatusUnauthorized {
		return false
	}
	switch result.body.Error {
	case "use_dpop_nonce":
		if !a.retriedNonce && result.nonce != "" && a.nonce != result.nonce {
			a.nonce, a.retriedNonce = result.nonce, true
			return true
		}
	case "invalid_dpop_proof":
		if !a.retriedClock && !result.date.IsZero() {
			a.serverTime, a.retriedClock = result.date.Unix(), true
			return true
		}
	}
	return false
}

func (r oauthReply) refreshCredential(cred OAuthCredential, usedNonce string) (OAuthCredential, error) {
	if r.body.Access == "" {
		return OAuthCredential{}, errors.New("Gemini OAuth: Google returned no access token")
	}
	if r.body.Scope != "" && !slices.Contains(strings.Fields(r.body.Scope), authQuotaScope) {
		return OAuthCredential{}, fmt.Errorf("%w: Google did not grant AI Ultra quota scope", ErrReauthRequired)
	}
	expires, err := r.expiry()
	if err != nil {
		return OAuthCredential{}, err
	}
	cred.ExpiresAt, cred.AccessToken, cred.DPoPNonce = expires, r.body.Access, usedNonce
	if r.nonce != "" {
		cred.DPoPNonce = r.nonce
	}
	if r.body.Refresh != "" {
		cred.RefreshToken = r.body.Refresh
	}
	return cred, nil
}

// Per OIDC Core 3.1.3.7, in an Authorization Code exchange with an ID token
// received *directly* from the authenticated Google token TLS endpoint, TLS
// authenticates the issuer instead of fetching JWKS for each login. Never use
// this for a callback's id_token, a user-submitted JWT, or a configurable / redirected issuer.
func validateEndpointIDToken(token, clientID, nonce string) error {
	bad := errors.New("Gemini OAuth: invalid ID token (issuer, audience, expiry or nonce)")
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[2] == "" {
		return bad
	}
	if _, err := base64.RawURLEncoding.DecodeString(parts[2]); err != nil {
		return bad
	}
	var header struct {
		Alg string `json:"alg"`
	}
	h, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || json.Unmarshal(h, &header) != nil || header.Alg != "RS256" {
		return bad
	}
	var claims struct {
		Iss             string `json:"iss"`
		Aud             string `json:"aud"`
		AuthorizedParty string `json:"azp"`
		Exp             int64  `json:"exp"`
		Nonce           string `json:"nonce"`
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || json.Unmarshal(b, &claims) != nil {
		return bad
	}
	if (claims.Iss != "https://accounts.google.com" && claims.Iss != "accounts.google.com") || claims.Aud != clientID || (claims.AuthorizedParty != "" && claims.AuthorizedParty != clientID) || claims.Exp <= time.Now().Add(-time.Minute).Unix() || subtle.ConstantTimeCompare([]byte(claims.Nonce), []byte(nonce)) != 1 {
		return bad
	}
	return nil
}

type oauthTokenBody struct {
	Access    string `json:"access_token"`
	Refresh   string `json:"refresh_token"`
	IDToken   string `json:"id_token"`
	Scope     string `json:"scope"`
	ExpiresIn *int64 `json:"expires_in"`
	Error     string `json:"error"`
}
type oauthReply struct {
	status int
	nonce  string
	date   time.Time
	body   oauthTokenBody
}

func (r oauthReply) expiry() (time.Time, error) {
	seconds := int64(3599)
	if r.body.ExpiresIn != nil {
		seconds = *r.body.ExpiresIn
	}
	if seconds <= 0 || seconds > int64((1<<63-1)/time.Second) {
		return time.Time{}, errors.New("Gemini OAuth: invalid access-token lifetime")
	}
	return time.Now().Add(time.Duration(seconds) * time.Second).UTC(), nil
}

func (r oauthReply) failure(op string) error {
	// A token error can echo user-controlled input or credentials. Surface only
	// known protocol codes and HTTP status, never arbitrary bodies/descriptions.
	code := r.body.Error
	switch code {
	case "access_denied", "invalid_request", "invalid_grant", "invalid_client", "unauthorized_client", "invalid_scope", "unsupported_grant_type", "use_dpop_nonce", "invalid_dpop_proof", "temporarily_unavailable", "server_error", "rate_limit_exceeded":
	default:
		code = "token_endpoint_error"
	}
	return fmt.Errorf("Gemini OAuth %s: HTTP %d %s", op, r.status, code)
}

func postOAuth(ctx context.Context, base *http.Client, cfg OAuthConfig, key *ecdsa.PrivateKey, claims authProofClaims, form url.Values) (oauthReply, error) {
	proof, err := signAuthProof(key, claims)
	if err != nil {
		return oauthReply{}, err
	}
	form.Set("client_id", cfg.ClientID)
	form.Set("client_secret", cfg.ClientSecret)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, authTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return oauthReply{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("DPoP", proof)
	if base == nil {
		base = http.DefaultClient
	}
	// In particular, 307/308 must not forward the grant or proof to a new host.
	client := http.Client{Transport: base.Transport, Timeout: base.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return oauthReply{}, ctx.Err()
		}
		return oauthReply{}, errors.New("Gemini OAuth: token endpoint transport failed")
	}
	defer resp.Body.Close()
	r := oauthReply{status: resp.StatusCode, nonce: resp.Header.Get("DPoP-Nonce")}
	r.date, _ = http.ParseTime(resp.Header.Get("Date"))
	const limit = 256 << 10
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		if ctx.Err() != nil {
			return oauthReply{}, ctx.Err()
		}
		return oauthReply{}, errors.New("Gemini OAuth: token response interrupted")
	}
	if len(b) > limit || json.Unmarshal(b, &r.body) != nil {
		return oauthReply{}, fmt.Errorf("Gemini OAuth: invalid token response (HTTP %d)", resp.StatusCode)
	}
	return r, nil
}

func oauthDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
