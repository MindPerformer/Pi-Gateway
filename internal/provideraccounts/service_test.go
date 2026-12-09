package provideraccounts

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pi-gateway/internal/accounts"
	"pi-gateway/internal/providers/gemini"
	"pi-gateway/internal/store"
)

type tokenTransport func(*http.Request) (*http.Response, error)

func (f tokenTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testService(t *testing.T) (*Service, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "accounts.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s := New(st, accounts.New(st, nil, nil, accounts.Options{}), nil)
	secret := "test-only-client-secret"
	if _, err = s.UpdateSettings(t.Context(), SettingsUpdate{ClientID: "operator-dev", ClientSecret: &secret, AppName: "OwnedApp", AppVersion: "1.2.3"}); err != nil {
		t.Fatal(err)
	}
	return s, st
}

func TestBoundFlowRefreshAndRelink(t *testing.T) {
	s, st := testService(t)
	ctx := t.Context()
	f, err := s.Start(ctx, "session-A", StartOptions{Name: "Named account"})
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(f.AuthURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("client_id") != "operator-dev" || q.Get("code_challenge") == "" || !strings.HasPrefix(f.RedirectURI, "http://127.0.0.1:") {
		t.Fatal("unexpected OAuth request")
	}
	privateKeyWasSent := false
	var exchanges, refreshes atomic.Int32
	var nonce string
	wire := &http.Client{Transport: tokenTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://oauth2.googleapis.com/token" {
			return nil, errors.New("unexpected network destination")
		}
		_ = r.ParseForm()
		if r.PostForm.Get("client_id") != "operator-dev" || r.PostForm.Get("client_secret") != "test-only-client-secret" || r.Header.Get("DPoP") == "" {
			return nil, errors.New("invalid grant exchange")
		}
		if strings.Contains(r.PostForm.Encode(), "DPoPKey") {
			privateKeyWasSent = true
		}
		b := map[string]any{"access_token": "fixture-first", "refresh_token": "fixture-r1", "scope": "https://www.googleapis.com/auth/generative-language.peruserquota", "expires_in": 90}
		switch r.PostForm.Get("grant_type") {
		case "authorization_code":
			exchanges.Add(1)
			claims, _ := json.Marshal(map[string]any{"iss": "https://accounts.google.com", "aud": "operator-dev", "exp": time.Now().Add(time.Hour).Unix(), "nonce": nonce})
			b["id_token"] = base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`)) + "." + base64.RawURLEncoding.EncodeToString(claims) + ".fixture"
		case "refresh_token":
			refreshes.Add(1)
			if r.PostForm.Get("refresh_token") != "fixture-r1" {
				return nil, errors.New("stale refresh")
			}
			time.Sleep(30 * time.Millisecond)
			b["access_token"] = "fixture-second"
			b["refresh_token"] = "fixture-r2"
			b["expires_in"] = 3600
		default:
			return nil, errors.New("unexpected grant type")
		}
		raw, _ := json.Marshal(b)
		return &http.Response{StatusCode: 200, Header: http.Header{"Dpop-Nonce": []string{"refresh-nonce"}}, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
	})}
	factory := func(proxy string) (*http.Client, error) {
		if proxy != "" {
			return nil, errors.New("unexpected proxy")
		}
		return wire, nil
	}
	s.httpClient = factory
	nonce = q.Get("nonce")
	callback := f.RedirectURI + "?" + url.Values{"state": {q.Get("state")}, "code": {"synthetic-code"}}.Encode()
	if _, err = s.Complete(ctx, "other-session", f.ID, callback); !errors.Is(err, ErrNoFlow) {
		t.Fatal("flow not bound to admin session")
	}
	if _, err = s.Complete(ctx, "session-A", f.ID, f.RedirectURI+"?state=wrong&code=unexpected"); err == nil || exchanges.Load() != 0 {
		t.Fatal("bad state reached exchange")
	}
	a, err := s.Complete(ctx, "session-A", f.ID, callback)
	if err != nil {
		t.Fatal(err)
	}
	if a.Provider != store.GeminiProvider || !strings.HasPrefix(a.AccountID, "gemini:") || a.AccessToken != "" || a.RefreshToken != "" || a.CodexLinked() {
		t.Fatal("Gemini credentials leaked into legacy account")
	}
	if _, err = s.Complete(ctx, "session-A", f.ID, callback); !errors.Is(err, ErrNoFlow) || exchanges.Load() != 1 {
		t.Fatal("grant replay accepted")
	}

	another := New(st, s.manager, nil)
	another.httpClient = factory
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, svc := range []*Service{s, another} {
		wg.Add(1)
		go func(svc *Service) {
			defer wg.Done()
			token, ua, e := svc.Authorize(ctx, a)
			if e == nil && (token != "fixture-second" || ua != "OwnedApp/1.2.3") {
				e = errors.New("unexpected refreshed grant")
			}
			errs <- e
		}(svc)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatal(e)
		}
	}
	if refreshes.Load() != 1 || privateKeyWasSent {
		t.Fatalf("refreshes=%d or unexpected key exposure", refreshes.Load())
	}
	saved, err := st.GeminiCredential(ctx, a.ID)
	if err != nil || saved.Refresh != "fixture-r2" || saved.GrantID != a.AccountID || saved.DPoPKey == "" || saved.DPoPNonce != "refresh-nonce" {
		t.Fatalf("incomplete persisted rotation: %v", err)
	}
	if _, err = s.Start(ctx, "owner", StartOptions{AccountID: a.ID, Name: "replace name"}); !errors.Is(err, ErrInvalidAccount) {
		t.Fatal("relink rewrote management fields")
	}
	f2, err := s.Start(ctx, "owner", StartOptions{AccountID: a.ID})
	if err != nil {
		t.Fatal(err)
	}
	u, _ = url.Parse(f2.AuthURL)
	nonce = u.Query().Get("nonce")
	replaced, err := s.Complete(ctx, "owner", f2.ID, f2.RedirectURI+"?code=new&state="+u.Query().Get("state"))
	if err != nil {
		t.Fatal(err)
	}
	if replaced.ID != a.ID || replaced.AccountID == a.AccountID || replaced.Name != "Named account" {
		t.Fatal("relink did not rotate grant identity and retain account policy")
	}
	if token, _, e := s.Authorize(ctx, a); !errors.Is(e, gemini.ErrReauthRequired) || token != "" || refreshes.Load() != 1 {
		t.Fatal("old continuation obtained the new grant")
	}
}

func TestProviderRoutingAndKeyRestrictions(t *testing.T) {
	s, st := testService(t)
	ctx := t.Context()
	chat := &store.Account{Name: "ChatGPT", AccessToken: "chat-only", Enabled: true, Status: store.AccountStatusReady}
	if err := st.CreateAccount(ctx, chat); err != nil {
		t.Fatal(err)
	}
	group := &store.AccountGroup{Name: "bound", Enabled: true}
	if err := st.CreateAccountGroup(ctx, group); err != nil {
		t.Fatal(err)
	}
	other := &store.AccountGroup{Name: "different", Enabled: true, DisabledModels: []string{"gemini-4-hydrogen"}}
	if err := st.CreateAccountGroup(ctx, other); err != nil {
		t.Fatal(err)
	}
	key := &store.APIKey{Name: "restricted", Enabled: true, GroupIDs: []int64{other.ID}}
	if err := st.CreateKey(ctx, key); err != nil {
		t.Fatal(err)
	}
	cred := store.ProviderCredential{ClientID: "operator-dev", Access: "google-only", Refresh: "grant", DPoPKey: "private-key-never-used", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
	a, err := st.CreateGeminiAccount(ctx, "Gemini", nil, []int64{group.ID}, cred)
	if err != nil {
		t.Fatal(err)
	}
	if a.ID == chat.ID {
		t.Fatal("account IDs collided")
	}
	none := func() {
		t.Helper()
		pool, e := s.Eligible(ctx, key)
		if e != nil || len(pool) != 0 {
			t.Fatalf("denied account visible: count=%d err=%v", len(pool), e)
		}
		if _, _, e = s.Acquire(ctx, key, "gemini-4-neon", a.ID); !errors.Is(e, accounts.ErrNoAccounts) {
			t.Fatalf("unauthorized pin: %v", e)
		}
	}
	none()
	if err = st.PatchGeminiAccount(ctx, a.ID, store.AccountManagementPatch{GroupIDs: []int64{}}); err != nil {
		t.Fatal(err)
	}
	pool, err := s.Eligible(ctx, key)
	if err != nil || len(pool) != 1 || len(pool[0].DisabledModels) != 1 || pool[0].DisabledModels[0] != "gemini-4-hydrogen" {
		t.Fatal("lost key-only model restriction")
	}
	if _, _, e := s.Acquire(ctx, key, "gemini-4-hydrogen", a.ID); !errors.Is(e, accounts.ErrModelUnavailable) {
		t.Fatalf("key group restrictions not enforced: %v", e)
	}
	chosen, release, e := s.Acquire(ctx, key, "gemini-4-neon", 0)
	if e != nil {
		t.Fatal(e)
	}
	if chosen.ID != a.ID {
		t.Fatal("wrong route")
	}
	release()
	release()
	if _, _, e := s.Acquire(ctx, key, "gemini-4-neon", chat.ID); !errors.Is(e, accounts.ErrNoAccounts) {
		t.Fatal("provider accepted a ChatGPT pin")
	}
	if _, _, e = s.Authorize(ctx, chat); !errors.Is(e, store.ErrAccountProvider) {
		t.Fatal("foreign token crossed authorization boundary")
	}
	if _, _, e = s.manager.EnsureFreshToken(ctx, chosen); !errors.Is(e, store.ErrAccountProvider) {
		t.Fatal("Gemini account entered legacy auth")
	}
	if known, e := st.GetAccount(ctx, a.ID); e != nil || known != nil {
		t.Fatal("legacy lookup found Gemini")
	}
	legacy, lr, e := s.manager.Acquire(ctx, key, "gpt-test")
	if e != nil {
		t.Fatal(e)
	}
	if legacy.ID != chat.ID {
		t.Fatal("Gemini selected in ChatGPT pool")
	}
	lr()
	var groupCount int
	if err = st.QueryRowContext(ctx, `SELECT COUNT(*) FROM provider_account_credentials WHERE account_row_id=?`, a.ID).Scan(&groupCount); err != nil || groupCount != 1 {
		t.Fatal("private record missing")
	}
	off := false
	if e := st.PatchGeminiAccount(ctx, a.ID, store.AccountManagementPatch{Enabled: &off}); e != nil {
		t.Fatal(e)
	}
	none()
	if _, _, e = s.Authorize(ctx, chosen); e == nil {
		t.Fatal("disabled account still authorized")
	}
	on := true
	_ = st.PatchGeminiAccount(ctx, a.ID, store.AccountManagementPatch{Enabled: &on})
	newSecret := "other-secret"
	if _, e = s.UpdateSettings(ctx, SettingsUpdate{ClientID: "different-approved-app", AppName: "App", AppVersion: "dev", ClientSecret: &newSecret}); e != nil {
		t.Fatal(e)
	}
	none()
	if _, _, e = s.Authorize(ctx, chosen); e == nil {
		t.Fatal("grant crossed app registration")
	}
	if _, e = s.UpdateSettings(ctx, SettingsUpdate{ClientID: "operator-dev", AppName: "App", AppVersion: "dev"}); e != nil {
		t.Fatal(e)
	}
	none()
	if e = st.DeleteAccount(ctx, a.ID); e != nil {
		t.Fatal(e)
	} // legacy delete cannot remove a provider grant
	if saved, e := st.GetProviderAccount(ctx, store.GeminiProvider, a.ID); e != nil || saved == nil {
		t.Fatal("legacy delete destroyed Gemini")
	}
	if e = st.DeleteGeminiAccount(ctx, a.ID); e != nil {
		t.Fatal(e)
	}
	if e = st.QueryRowContext(ctx, `SELECT COUNT(*) FROM provider_account_credentials WHERE account_row_id=?`, a.ID).Scan(&groupCount); e != nil || groupCount != 0 {
		t.Fatal("orphan grant after deletion")
	}
}

func TestRefreshLeaseDoesNotOverrideReauthorization(t *testing.T) {
	_, st := testService(t)
	ctx := context.Background()
	gr := store.ProviderCredential{ClientID: "operator-dev", Access: "first-access", Refresh: "grant1", DPoPKey: "first-key", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
	a, e := st.CreateGeminiAccount(ctx, "A", nil, nil, gr)
	if e != nil {
		t.Fatal(e)
	}
	first, e := st.GeminiCredential(ctx, a.ID)
	if e != nil {
		t.Fatal(e)
	}
	ok, e := st.ClaimGeminiRefresh(ctx, a.ID, first.Revision, "worker", 0, 30000)
	if e != nil || !ok {
		t.Fatal("could not claim")
	}
	next := gr
	next.Refresh = "grant2"
	next.DPoPKey = "second-key"
	if e = st.ReplaceGeminiGrant(ctx, a.ID, first.Revision, next); e != nil {
		t.Fatal(e)
	}
	if e = st.FinishGeminiRefresh(ctx, a.ID, first.Revision, "worker", gr); e == nil {
		t.Fatal("stale refresh overwrote new grant")
	}
	if e = st.FailGeminiRefresh(ctx, a.ID, first.Revision, "worker", true); e != nil {
		t.Fatal(e)
	}
	c, e := st.GeminiCredential(ctx, a.ID)
	if e != nil || c.Refresh != next.Refresh || c.GrantID == first.GrantID {
		t.Fatal(fmt.Errorf("new authorization corrupted: %w", e))
	}
}
