package gemini

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// This fake issuer is the entire outbound transport. No real OAuth client,
// user's subscription, Google endpoints or billable model APIs are contacted.
const fixtureRedirect = "http://127.0.0.1:49321/oauth2callback"

var fixtureOAuthCfg = OAuthConfig{ClientID: "fixture-desktop-app", ClientSecret: "fixture-server-side-secret"}

type authFixtureTransport func(*http.Request) (*http.Response, error)

func (f authFixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func authFixtureReply(status int, body any, hdr map[string]string) *http.Response {
	b, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	h := http.Header{}
	for k, v := range hdr {
		h.Set(k, v)
	}
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(string(b)))}
}
func authFixtureFlow(t *testing.T) *OAuthFlow {
	t.Helper()
	f, err := BeginOAuth(fixtureOAuthCfg, fixtureRedirect)
	if err != nil {
		t.Fatal(err)
	}
	return f
}
func authFixtureIDToken(issuer, aud, nonce string, exp int64) string {
	// The endpoint's directly delivered ID token is authenticated by the
	// transport in this grant, not by an external discovery/JWKS call.
	claims, _ := json.Marshal(map[string]any{"sub": "synthetic-only", "iss": issuer, "aud": aud, "nonce": nonce, "exp": exp})
	b64 := base64.RawURLEncoding
	return b64.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + b64.EncodeToString(claims) + "." + b64.EncodeToString([]byte("synthetic-signature"))
}
func authFixtureGrant(nonce string) map[string]any {
	return map[string]any{"access_token": "fake-access", "refresh_token": "fake-refresh", "expires_in": 3599, "scope": authScopes, "id_token": authFixtureIDToken("https://accounts.google.com", fixtureOAuthCfg.ClientID, nonce, time.Now().Add(time.Hour).Unix())}
}
func authFixtureProof(t *testing.T, r *http.Request) (authProofClaims, authJWK) {
	t.Helper()
	if r.Method != "POST" || r.URL.String() != authTokenURL || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" || r.Header.Get("Accept") != "application/json" || r.Header.Get("Authorization") != "" {
		t.Errorf("unexpected token endpoint request: %s %s", r.Method, r.URL.Host)
	}
	if err := r.ParseForm(); err != nil {
		t.Fatal(err)
	}
	if r.PostForm.Get("client_id") != fixtureOAuthCfg.ClientID || r.PostForm.Get("client_secret") != fixtureOAuthCfg.ClientSecret {
		t.Error("did not use configured Desktop client")
	}
	parts := strings.Split(r.Header.Get("DPoP"), ".")
	if len(parts) != 3 {
		t.Fatal("missing DPoP JWS")
	}
	decode := func(s string) []byte {
		b, e := base64.RawURLEncoding.DecodeString(s)
		if e != nil {
			t.Fatal(e)
		}
		return b
	}
	var header struct {
		Typ string            `json:"typ"`
		Alg string            `json:"alg"`
		JWK map[string]string `json:"jwk"`
	}
	if err := json.Unmarshal(decode(parts[0]), &header); err != nil {
		t.Fatal(err)
	}
	if header.Typ != "dpop+jwt" || header.Alg != "ES256" || len(header.JWK) != 4 || header.JWK["kty"] != "EC" || header.JWK["crv"] != "P-256" {
		t.Fatal("bad/public-private mixed DPoP header")
	}
	x, y := decode(header.JWK["x"]), decode(header.JWK["y"])
	if len(x) != 32 || len(y) != 32 {
		t.Fatal("invalid public coordinates")
	}
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append(append([]byte{4}, x...), y...))
	if err != nil {
		t.Fatal(err)
	}
	sig := decode(parts[2])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if len(sig) != 64 || !ecdsa.Verify(pub, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("invalid ES256 raw R||S signature")
	}
	var claims authProofClaims
	if err := json.Unmarshal(decode(parts[1]), &claims); err != nil {
		t.Fatal(err)
	}
	if claims.HTU != authTokenURL || claims.HTM != "POST" || claims.JTI == "" || claims.IAT == 0 {
		t.Fatal("invalid token proof claims")
	}
	return claims, authJWK{Kty: "EC", Crv: "P-256", X: header.JWK["x"], Y: header.JWK["y"]}
}

func TestOAuthLoginGrantContract(t *testing.T) {
	f := authFixtureFlow(t)
	authURL, err := url.Parse(f.AuthURL)
	if err != nil {
		t.Fatal(err)
	}
	q := authURL.Query()
	if authURL.Scheme+"://"+authURL.Host+authURL.Path != authAuthorizeURL || q.Get("client_id") != fixtureOAuthCfg.ClientID || q.Get("scope") != authScopes || q.Get("response_type") != "code" || q.Get("redirect_uri") != fixtureRedirect || q.Get("code_challenge_method") != "S256" || q.Get("state") != f.State || q.Get("nonce") == q.Get("state") || len(q.Get("nonce")) < 43 || len(f.State) < 43 || strings.Contains(f.AuthURL, fixtureOAuthCfg.ClientSecret) {
		t.Fatal("incorrect sign-in parameters or secret in browser URL")
	}
	other := authFixtureFlow(t)
	if other.State == f.State || other.nonce == f.nonce || other.verifier == f.verifier {
		t.Fatal("separate login flows reused random values")
	}
	var exchangePub authJWK
	calls := 0
	client := &http.Client{Transport: authFixtureTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		claims, pub := authFixtureProof(t, r)
		exchangePub = pub
		form := r.PostForm
		v := form.Get("code_verifier")
		challenge := sha256.Sum256([]byte(v))
		decodedCodeJTI := sha256.Sum256([]byte("4/sample code"))
		if len(v) < 43 || len(v) > 128 || q.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(challenge[:]) || form.Get("code") != "4/sample code" || form.Get("redirect_uri") != fixtureRedirect || form.Get("grant_type") != "authorization_code" || claims.JTI != base64.RawURLEncoding.EncodeToString(decodedCodeJTI[:]) || claims.Nonce != "" {
			t.Fatal("incorrect PKCE, decoded code hash or exchange grant")
		}
		return authFixtureReply(200, authFixtureGrant(q.Get("nonce")), map[string]string{"DPoP-Nonce": "exchange-only"}), nil
	})}
	callback := fixtureRedirect + "?state=" + q.Get("state") + "&code=4%2Fsample%20code"
	cred, err := f.Exchange(t.Context(), client, callback)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || cred.AccessToken != "fake-access" || cred.RefreshToken != "fake-refresh" || cred.DPoPNonce != "" || time.Until(cred.ExpiresAt) < 3598*time.Second {
		t.Fatal("incorrect persisted grant / exchange nonce retained")
	}
	key, err := decodeAuthKey(cred.DPoPKey)
	if err != nil {
		t.Fatal(err)
	}
	persisted, _ := authPublicJWK(key)
	if persisted != exchangePub {
		t.Fatal("saved refresh key differs from code-exchange key")
	}
	public, _ := json.Marshal(cred)
	for _, s := range []string{cred.AccessToken, cred.RefreshToken, "dpop", "nonce", "id_token"} {
		if strings.Contains(string(public), s) {
			t.Fatal("private material in public credential encoding")
		}
	}
	if _, err = f.Exchange(t.Context(), client, callback); err == nil || calls != 1 {
		t.Fatal("authorization code was replayed")
	}
}

func TestOAuthCallbackValidation(t *testing.T) {
	for _, uri := range []string{"https://example.com/oauth2callback", "http://0.0.0.0:5000/oauth2callback", "http://127.0.0.1:5000/other", "http://127.0.0.1:65536/oauth2callback", "http://127.0.0.1:0/oauth2callback", "http://127.0.0.1/oauth2callback", fixtureRedirect + "?evil=1", fixtureRedirect + "#frag", "http://user@127.0.0.1:4000/oauth2callback"} {
		if _, err := BeginOAuth(fixtureOAuthCfg, uri); err == nil {
			t.Fatalf("accepted non-loopback/invalid redirect %q", uri)
		}
	}
	if _, err := BeginOAuth(OAuthConfig{ClientID: "dummy"}, fixtureRedirect); !errors.Is(err, ErrOAuthUnconfigured) {
		t.Fatal("client not configured")
	}
	f := authFixtureFlow(t)
	calls := 0
	client := &http.Client{Transport: authFixtureTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		return authFixtureReply(400, map[string]string{"error": "invalid_grant"}, nil), nil
	})}
	for _, s := range []string{"raw-code", fixtureRedirect + "?code=abc", fixtureRedirect + "?code=abc&state=x", fixtureRedirect + "?code=abc&state=" + f.State + "&state=x", fixtureRedirect + "?code=a&code=b&state=" + f.State, "https://evil.example/?code=c&state=" + f.State, fixtureRedirect + "?state=" + f.State + "&code=a&error=access_denied"} {
		if _, err := f.Exchange(t.Context(), client, s); err == nil {
			t.Fatalf("accepted invalid callback")
		}
	}
	if calls != 0 {
		t.Fatalf("bad callback contacted token endpoint %d times", calls)
	}
	if _, err := f.Exchange(t.Context(), client, fixtureRedirect+"?state="+f.State+"&error=access_denied"); err == nil || !strings.Contains(err.Error(), "canceled") {
		t.Fatal("consent cancellation not recognized")
	}
	if _, err := f.Exchange(t.Context(), client, fixtureRedirect+"?state="+f.State+"&code=x"); err == nil {
		t.Fatal("replayed canceled flow")
	}
	expired := authFixtureFlow(t)
	expired.ExpiresAt = time.Now().Add(-time.Second)
	if _, err := expired.Exchange(t.Context(), client, fixtureRedirect+"?state="+expired.State+"&code=x"); err == nil || calls != 0 {
		t.Fatal("expired flow reached exchange")
	}
}

func TestOAuthConcurrentDuplicateCallbackOnlyExchangesOnce(t *testing.T) {
	f := authFixtureFlow(t)
	var n atomic.Int32
	client := &http.Client{Transport: authFixtureTransport(func(r *http.Request) (*http.Response, error) {
		n.Add(1)
		return authFixtureReply(200, authFixtureGrant(f.nonce), nil), nil
	})}
	url := fixtureRedirect + "?code=example&state=" + f.State
	done := make(chan error, 2)
	for range 2 {
		go func() { _, err := f.Exchange(t.Context(), client, url); done <- err }()
	}
	a, b := <-done, <-done
	if (a == nil) == (b == nil) || n.Load() != 1 {
		t.Fatal("duplicate callback exchanged twice, or both failed")
	}
}

func TestOAuthRejectsInvalidGrantEvidence(t *testing.T) {
	for _, test := range []string{"missing-quota-scope", "missing-id-token", "wrong-nonce", "wrong-client", "wrong-issuer", "expired", "missing-refresh", "negative-expiry"} {
		t.Run(test, func(t *testing.T) {
			f := authFixtureFlow(t)
			body := authFixtureGrant(f.nonce)
			clientID, issuer, nonce, exp := fixtureOAuthCfg.ClientID, "https://accounts.google.com", f.nonce, time.Now().Add(5*time.Minute).Unix()
			switch test {
			case "missing-quota-scope":
				body["scope"] = "openid email profile"
			case "wrong-nonce":
				nonce = "other-flow"
			case "wrong-client":
				clientID = "other-app"
			case "wrong-issuer":
				issuer = "https://evil.example"
			case "expired":
				exp = time.Now().Add(-2 * time.Minute).Unix()
			case "missing-refresh":
				delete(body, "refresh_token")
			case "negative-expiry":
				body["expires_in"] = -1
			}
			body["id_token"] = authFixtureIDToken(issuer, clientID, nonce, exp)
			if test == "missing-id-token" {
				delete(body, "id_token")
			}
			client := &http.Client{Transport: authFixtureTransport(func(r *http.Request) (*http.Response, error) { return authFixtureReply(200, body, nil), nil })}
			cred, err := f.Exchange(t.Context(), client, fixtureRedirect+"?state="+f.State+"&code=x")
			if err == nil || cred.RefreshToken != "" || strings.Contains(err.Error(), "fake-") {
				t.Fatal("unverified credential accepted or leaked")
			}
		})
	}
}

func authFixtureCred(t *testing.T) OAuthCredential {
	t.Helper()
	key, err := newAuthKey()
	if err != nil {
		t.Fatal(err)
	}
	j, err := encodeAuthKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return OAuthCredential{AccessToken: "old", RefreshToken: "fixture-refresh-only", DPoPKey: j, DPoPNonce: "cached-nonce"}
}

func TestOAuthRefreshChallengeOrdersAndRotation(t *testing.T) {
	for _, nonceFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("nonce_first=%v", nonceFirst), func(t *testing.T) {
			old := authFixtureCred(t)
			expectedKey, _ := decodeAuthKey(old.DPoPKey)
			expectedPub, _ := authPublicJWK(expectedKey)
			serverTime := time.Date(2025, 5, 10, 12, 0, 0, 0, time.UTC)
			var proofs []authProofClaims
			client := &http.Client{Transport: authFixtureTransport(func(r *http.Request) (*http.Response, error) {
				claims, pub := authFixtureProof(t, r)
				if pub != expectedPub || r.PostForm.Get("refresh_token") != old.RefreshToken || r.PostForm.Get("grant_type") != "refresh_token" || r.PostForm.Has("code_verifier") {
					t.Fatal("refresh used wrong proof key or grant")
				}
				proofs = append(proofs, claims)
				i := len(proofs)
				if i > 3 {
					t.Fatal("refresh was not bounded")
				}
				if i == 3 {
					hdr := map[string]string{}
					if !nonceFirst {
						hdr["DPoP-Nonce"] = "success-nonce"
					}
					return authFixtureReply(200, map[string]any{"access_token": "fresh", "refresh_token": "rotated"}, hdr), nil
				}
				if (i == 1) == nonceFirst {
					return authFixtureReply(400, map[string]string{"error": "use_dpop_nonce"}, map[string]string{"DPoP-Nonce": "fresh-nonce"}), nil
				}
				return authFixtureReply(400, map[string]string{"error": "invalid_dpop_proof"}, map[string]string{"Date": serverTime.Format(http.TimeFormat)}), nil
			})}
			cred, err := RefreshOAuth(t.Context(), client, fixtureOAuthCfg, old)
			if err != nil {
				t.Fatal(err)
			}
			wantNonce := "fresh-nonce"
			if !nonceFirst {
				wantNonce = "success-nonce"
			}
			if len(proofs) != 3 || cred.DPoPNonce != wantNonce || cred.DPoPKey != old.DPoPKey || cred.RefreshToken != "rotated" || cred.AccessToken != "fresh" || time.Until(cred.ExpiresAt) < 3598*time.Second {
				t.Fatal("incorrect persisted credential")
			}
			if proofs[0].Nonce != old.DPoPNonce || proofs[2].Nonce != "fresh-nonce" || proofs[2].IAT != serverTime.Unix() {
				t.Fatal("nonce or clock proof did not reach success")
			}
			seen := map[string]bool{}
			for _, p := range proofs {
				if seen[p.JTI] {
					t.Fatal("refresh jti reused")
				}
				seen[p.JTI] = true
			}
		})
	}
}

func TestOAuthRefreshFailClosedAndBounded(t *testing.T) {
	for _, s := range []struct {
		code          string
		status, calls int
		reauth        bool
	}{{"use_dpop_nonce", 400, 2, false}, {"invalid_dpop_proof", 400, 2, false}, {"invalid_grant", 400, 1, true}, {"unauthorized_client", 401, 1, true}, {"unauthorized_client", 403, 1, true}, {"server_error", 503, 1, false}, {"invalid_dpop_proof", 500, 1, false}, {"fixture-sensitive-data", 400, 1, false}} {
		t.Run(s.code+fmt.Sprint(s.status), func(t *testing.T) {
			old := authFixtureCred(t)
			calls := 0
			client := &http.Client{Transport: authFixtureTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				return authFixtureReply(s.status, map[string]string{"error": s.code, "error_description": "fixture-sensitive-data"}, map[string]string{"DPoP-Nonce": fmt.Sprint("n", calls), "Date": time.Now().UTC().Format(http.TimeFormat)}), nil
			})}
			c, err := RefreshOAuth(t.Context(), client, fixtureOAuthCfg, old)
			if err == nil || errors.Is(err, ErrReauthRequired) != s.reauth || strings.Contains(err.Error(), "fixture-sensitive-data") || c.AccessToken != "" || calls != s.calls {
				t.Fatalf("incorrect terminal handling: %v, attempts=%d", err, calls)
			}
		})
	}
	old := authFixtureCred(t)
	var broken authJWK
	if err := json.Unmarshal([]byte(old.DPoPKey), &broken); err != nil {
		t.Fatal(err)
	}
	broken.Y = "mismatched-public-coordinate"
	b, _ := json.Marshal(broken)
	old.DPoPKey = string(b)
	client := &http.Client{Transport: authFixtureTransport(func(r *http.Request) (*http.Response, error) {
		t.Fatal("contacted Google with corrupt credential")
		return nil, nil
	})}
	if _, err := RefreshOAuth(t.Context(), client, fixtureOAuthCfg, old); !errors.Is(err, ErrReauthRequired) {
		t.Fatal("corrupted bound key did not require reauthentication")
	}
}

func TestOAuthNoRedirectsOrUnexpectedRetries(t *testing.T) {
	for _, redirect := range []bool{true, false} {
		t.Run(fmt.Sprint(redirect), func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: authFixtureTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.String() != authTokenURL {
					t.Fatal("upstream redirect forwarded credentials")
				}
				if redirect {
					return authFixtureReply(307, map[string]string{}, map[string]string{"Location": "https://other.example/collect"}), nil
				}
				return nil, errors.New("fixture-transport-error-with-secret")
			})}
			_, err := RefreshOAuth(t.Context(), client, fixtureOAuthCfg, authFixtureCred(t))
			if err == nil || calls != 1 || strings.Contains(err.Error(), "with-secret") {
				t.Fatal("redirect/transport failure retried or leaked details")
			}
		})
	}
}

func TestOAuthRefreshRetainsGrantWhenNoRotationAndHonorsContext(t *testing.T) {
	old := authFixtureCred(t)
	client := &http.Client{Transport: authFixtureTransport(func(r *http.Request) (*http.Response, error) {
		return authFixtureReply(200, map[string]string{"access_token": "new", "scope": authQuotaScope}, nil), nil
	})}
	next, err := RefreshOAuth(t.Context(), client, fixtureOAuthCfg, old)
	if err != nil {
		t.Fatal(err)
	}
	if next.DPoPNonce != old.DPoPNonce || next.RefreshToken != old.RefreshToken {
		t.Fatal("refresh lost existing grant fields")
	}
	ctx, cancel := context.WithCancel(t.Context())
	client.Transport = authFixtureTransport(func(r *http.Request) (*http.Response, error) {
		cancel()
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	defer cancel()
	if _, err = RefreshOAuth(ctx, client, fixtureOAuthCfg, old); !errors.Is(err, context.Canceled) {
		t.Fatalf("context cancellation lost: %v", err)
	}
}

func TestOAuthScopeMatchesExactWord(t *testing.T) {
	f := authFixtureFlow(t)
	grant := authFixtureGrant(f.nonce)
	grant["scope"] = authQuotaScope + ".extra"
	c := &http.Client{Transport: authFixtureTransport(func(*http.Request) (*http.Response, error) { return authFixtureReply(200, grant, nil), nil })}
	if _, err := f.Exchange(t.Context(), c, fixtureRedirect+"?state="+f.State+"&code=test"); err == nil {
		t.Fatal("scope prefix accepted")
	}
	q, _ := url.Parse(f.AuthURL)
	scopes := strings.Fields(q.Query().Get("scope"))
	if len(scopes) != 4 || !slices.Contains(scopes, authQuotaScope) {
		t.Fatal("incorrect scopes requested")
	}
}

func TestOAuthIDTokenAuthorizedParty(t *testing.T) {
	b64 := base64.RawURLEncoding
	claims := map[string]any{"iss": "accounts.google.com", "aud": "our-client", "exp": time.Now().Add(time.Minute).Unix(), "nonce": "our-nonce"}
	header := b64.EncodeToString([]byte(`{"alg":"RS256"}`))
	for _, party := range []string{"our-client", "some-other-client"} {
		claims["azp"] = party
		payload, _ := json.Marshal(claims)
		token := header + "." + b64.EncodeToString(payload) + ".Zml4dHVyZQ"
		err := validateEndpointIDToken(token, "our-client", "our-nonce")
		if (err == nil) != (party == "our-client") {
			t.Fatal("incorrect authorized-party validation")
		}
	}
}

func TestOAuthRefreshExplicitScopeRemoval(t *testing.T) {
	client := &http.Client{Transport: authFixtureTransport(func(*http.Request) (*http.Response, error) {
		return authFixtureReply(200, map[string]string{"access_token": "not-usable-for-quota", "scope": "openid email"}, nil), nil
	})}
	if cred, err := RefreshOAuth(t.Context(), client, fixtureOAuthCfg, authFixtureCred(t)); !errors.Is(err, ErrReauthRequired) || cred.AccessToken != "" {
		t.Fatal("revoked scope accepted on refresh")
	}
}
