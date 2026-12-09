// Package provideraccounts manages provider-owned OAuth grants without exposing
// them to the legacy ChatGPT scheduler, admin export or inference adapter.
package provideraccounts

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"pi-gateway/internal/accounts"
	"pi-gateway/internal/egress"
	"pi-gateway/internal/providers/gemini"
	"pi-gateway/internal/store"
)

type Service struct {
	st         *store.Store
	manager    *accounts.Manager
	httpClient func(string) (*http.Client, error)
	mu         sync.Mutex
	flows      map[string]*pending
}

func New(st *store.Store, manager *accounts.Manager, factory *egress.Factory) *Service {
	if factory == nil {
		factory = egress.NewFactory(egress.Options{})
	}
	return &Service{st: st, manager: manager, httpClient: factory.HTTPClient, flows: make(map[string]*pending)}
}

type Settings struct {
	ClientID               string   `json:"clientId"`
	ClientSecretConfigured bool     `json:"clientSecretConfigured"`
	AppName                string   `json:"appName"`
	AppVersion             string   `json:"appVersion"`
	Configured             bool     `json:"configured"`
	Models                 []string `json:"models"`
}
type SettingsUpdate struct {
	ClientID     string  `json:"clientId"`
	ClientSecret *string `json:"clientSecret,omitempty"`
	AppName      string  `json:"appName"`
	AppVersion   string  `json:"appVersion"`
}

var productToken = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9+._-]{0,95}$`)
var ErrInvalidSettings = errors.New("use your approved desktop OAuth client and a product name/version containing letters, digits, period, underscore, plus or hyphen")

func profile(c store.ProviderOAuthSettings) (gemini.OAuthConfig, string) {
	cfg := gemini.OAuthConfig{ClientID: c.ClientID, ClientSecret: c.ClientSecret}
	return cfg, c.AppName + "/" + c.AppVersion
}
func (s *Service) Settings(ctx context.Context) (Settings, error) {
	c, err := s.st.GeminiOAuthSettings(ctx)
	if err != nil {
		return Settings{}, err
	}
	cfg, _ := profile(c)
	return Settings{ClientID: c.ClientID, ClientSecretConfigured: c.ClientSecret != "", AppName: c.AppName, AppVersion: c.AppVersion, Configured: cfg.Ready(), Models: gemini.ModelIDs()}, nil
}
func (s *Service) UpdateSettings(ctx context.Context, u SettingsUpdate) (Settings, error) {
	u.ClientID = strings.TrimSpace(u.ClientID)
	u.AppName = strings.TrimSpace(u.AppName)
	u.AppVersion = strings.TrimSpace(u.AppVersion)
	if strings.EqualFold(u.AppName, "pi") || !productToken.MatchString(u.AppName) || !productToken.MatchString(u.AppVersion) || len(u.ClientID) > 512 || strings.ContainsAny(u.ClientID, " \r\n\t") {
		return Settings{}, ErrInvalidSettings
	}
	if u.ClientSecret != nil {
		v := strings.TrimSpace(*u.ClientSecret)
		if len(v) > 2048 || strings.ContainsAny(v, "\r\n\t") {
			return Settings{}, ErrInvalidSettings
		}
		u.ClientSecret = &v
	}
	if err := s.st.SetGeminiOAuthSettings(ctx, u.ClientID, u.AppName, u.AppVersion, u.ClientSecret); err != nil {
		return Settings{}, err
	}
	return s.Settings(ctx)
}

func (s *Service) Eligible(ctx context.Context, key *store.APIKey) ([]*store.Account, error) {
	c, err := s.st.GeminiOAuthSettings(ctx)
	if err != nil {
		return nil, err
	}
	cfg, _ := profile(c)
	if !cfg.Ready() {
		return []*store.Account{}, nil
	}
	return s.manager.EligibleProvider(ctx, key, store.GeminiProvider, cfg.ClientID, "", 0)
}
func (s *Service) Acquire(ctx context.Context, key *store.APIKey, model string, pinned int64) (*store.Account, func(), error) {
	if !gemini.HasModel(model) {
		return nil, nil, accounts.ErrModelUnavailable
	}
	c, err := s.st.GeminiOAuthSettings(ctx)
	if err != nil {
		return nil, nil, err
	}
	cfg, _ := profile(c)
	if !cfg.Ready() {
		return nil, nil, accounts.ErrNoAccounts
	}
	return s.manager.AcquireProvider(ctx, key, store.GeminiProvider, cfg.ClientID, model, pinned)
}

func fromOAuth(clientID string, c gemini.OAuthCredential) store.ProviderCredential {
	return store.ProviderCredential{ClientID: clientID, Access: c.AccessToken, Refresh: c.RefreshToken, DPoPKey: c.DPoPKey, DPoPNonce: c.DPoPNonce, ExpiresAt: c.ExpiresAt.UnixMilli()}
}
func toOAuth(c store.ProviderCredential) gemini.OAuthCredential {
	return gemini.OAuthCredential{AccessToken: c.Access, RefreshToken: c.Refresh, DPoPKey: c.DPoPKey, DPoPNonce: c.DPoPNonce, ExpiresAt: time.UnixMilli(c.ExpiresAt)}
}

func (s *Service) Authorize(ctx context.Context, a *store.Account) (bearer, userAgent string, err error) {
	if a == nil || a.Provider != store.GeminiProvider {
		return "", "", store.ErrAccountProvider
	}
	for {
		c, err := s.st.GeminiOAuthSettings(ctx)
		if err != nil {
			return "", "", err
		}
		cfg, ua := profile(c)
		if !cfg.Ready() {
			return "", "", gemini.ErrOAuthUnconfigured
		}
		cred, err := s.st.GeminiCredential(ctx, a.ID)
		if err != nil {
			return "", "", err
		}
		if a.AccountID == "" || a.AccountID != cred.GrantID || cred.ClientID != cfg.ClientID {
			return "", "", gemini.ErrReauthRequired
		}
		if cred.Access != "" && time.Until(time.UnixMilli(cred.ExpiresAt)) > 5*time.Minute {
			return cred.Access, ua, nil
		}
		owner := uuid.NewString()
		now := time.Now()
		held, err := s.st.ClaimGeminiRefresh(ctx, a.ID, cred.Revision, owner, now.UnixMilli(), now.Add(55*time.Second).UnixMilli())
		if err != nil {
			return "", "", err
		}
		if held {
			_, err := s.refresh(ctx, a, owner, cfg, cred)
			if err != nil {
				return "", "", err
			}
			latest, err := s.st.GeminiCredential(ctx, a.ID)
			if err != nil {
				return "", "", err
			}
			if latest.GrantID != a.AccountID || latest.ClientID != cfg.ClientID {
				return "", "", gemini.ErrReauthRequired
			}
			return latest.Access, ua, nil
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", "", ctx.Err()
		case <-timer.C:
		}
	}
}
func (s *Service) refresh(ctx context.Context, a *store.Account, owner string, cfg gemini.OAuthConfig, cred store.ProviderCredential) (string, error) {
	client, err := s.httpClient(a.ProxyURL)
	var replacement gemini.OAuthCredential
	if err == nil {
		bounded, cancel := context.WithTimeout(ctx, 40*time.Second)
		defer cancel()
		replacement, err = gemini.RefreshOAuth(bounded, client, cfg, toOAuth(cred))
	}
	// Rotated credentials must still be saved when the caller goes away just
	// after Google accepted a refresh. No database lock spanned the HTTP call.
	save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err != nil {
		if saveErr := s.st.FailGeminiRefresh(save, a.ID, cred.Revision, owner, errors.Is(err, gemini.ErrReauthRequired)); saveErr != nil {
			return "", saveErr
		}
		return "", err
	}
	if err = s.st.FinishGeminiRefresh(save, a.ID, cred.Revision, owner, fromOAuth(cfg.ClientID, replacement)); err != nil {
		return "", err
	}
	return replacement.AccessToken, nil
}
