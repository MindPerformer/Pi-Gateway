package provideraccounts

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/google/uuid"

	"pi-gateway/internal/providers/gemini"
	"pi-gateway/internal/store"
)

type StartOptions struct {
	Name      string  `json:"name"`
	GroupIDs  []int64 `json:"groupIds"`
	ProxyID   *int64  `json:"proxyId"`
	AccountID int64   `json:"accountId"`
}
type FlowInfo struct {
	ID          string    `json:"flowId"`
	AuthURL     string    `json:"authUrl"`
	RedirectURI string    `json:"redirectUri"`
	ExpiresAt   time.Time `json:"expiresAt"`
}
type pending struct {
	flow         *gemini.OAuthFlow
	owner        [32]byte
	input        StartOptions
	clientID     string
	revision     int64
	registration [32]byte
}

var ErrNoFlow = errors.New("Gemini sign-in session not found or expired; start sign-in again")
var ErrFlowLimit = errors.New("too many pending Gemini sign-ins; finish an existing one")
var ErrInvalidAccount = errors.New("invalid Gemini account, group or proxy selection")

func (s *Service) Start(ctx context.Context, session string, in StartOptions) (FlowInfo, error) {
	if session == "" || in.AccountID < 0 || len(in.Name) > 200 || len(in.GroupIDs) > 100 || (in.ProxyID != nil && *in.ProxyID <= 0) {
		return FlowInfo{}, ErrInvalidAccount
	}
	c, err := s.st.GeminiOAuthSettings(ctx)
	if err != nil {
		return FlowInfo{}, err
	}
	cfg, _ := profile(c)
	if !cfg.Ready() {
		return FlowInfo{}, gemini.ErrOAuthUnconfigured
	}
	var revision int64
	if in.AccountID != 0 {
		if in.ProxyID != nil || in.GroupIDs != nil || in.Name != "" {
			return FlowInfo{}, ErrInvalidAccount
		}
		a, err := s.st.GetProviderAccount(ctx, store.GeminiProvider, in.AccountID)
		if err != nil {
			return FlowInfo{}, err
		}
		if a == nil {
			return FlowInfo{}, ErrInvalidAccount
		}
		revision, err = s.st.GeminiGrantRevision(ctx, in.AccountID)
		if err != nil {
			return FlowInfo{}, err
		}
	} else {
		in.Name = strings.TrimSpace(in.Name)
		if in.Name == "" {
			in.Name = "Gemini"
		}
		for _, id := range in.GroupIDs {
			if id <= 0 {
				return FlowInfo{}, ErrInvalidAccount
			}
			g, err := s.st.GetAccountGroup(ctx, id)
			if err != nil {
				return FlowInfo{}, err
			}
			if g == nil {
				return FlowInfo{}, ErrInvalidAccount
			}
		}
		if _, err = s.proxy(ctx, in.ProxyID); err != nil {
			return FlowInfo{}, err
		}
	}
	// For a web admin the browser may be on another machine. Never redirect a
	// desktop grant to the public gateway: the admin pastes the complete
	// loopback URL back over their existing authenticated management session.
	port, err := rand.Int(rand.Reader, big.NewInt(16384))
	if err != nil {
		return FlowInfo{}, err
	}
	redirect := fmt.Sprintf("http://127.0.0.1:%d%s", 49152+port.Int64(), gemini.OAuthCallbackPath)
	f, err := gemini.BeginOAuth(cfg, redirect)
	if err != nil {
		return FlowInfo{}, err
	}
	id := uuid.NewString()
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, p := range s.flows {
		if !now.Before(p.flow.ExpiresAt) {
			delete(s.flows, k)
		}
	}
	if len(s.flows) >= 128 {
		return FlowInfo{}, ErrFlowLimit
	}
	s.flows[id] = &pending{flow: f, owner: sha256.Sum256([]byte(session)), input: in, clientID: cfg.ClientID, revision: revision, registration: sha256.Sum256([]byte(cfg.ClientSecret))}
	time.AfterFunc(time.Until(f.ExpiresAt), func() { s.mu.Lock(); delete(s.flows, id); s.mu.Unlock() })
	return FlowInfo{id, f.AuthURL, f.RedirectURI, f.ExpiresAt}, nil
}
func (s *Service) proxy(ctx context.Context, id *int64) (string, error) {
	if id == nil {
		return "", nil
	}
	p, err := s.st.GetProxy(ctx, *id)
	if err != nil {
		return "", err
	}
	if p == nil {
		return "", ErrInvalidAccount
	}
	return p.URL, nil
}
func (s *Service) Complete(ctx context.Context, session, flowID, redirect string) (*store.Account, error) {
	if session == "" || redirect == "" || len(redirect) > 8192 {
		return nil, ErrNoFlow
	}
	s.mu.Lock()
	p := s.flows[flowID]
	s.mu.Unlock()
	if p == nil || p.owner != sha256.Sum256([]byte(session)) || !time.Now().Before(p.flow.ExpiresAt) {
		return nil, ErrNoFlow
	}
	c, err := s.st.GeminiOAuthSettings(ctx)
	if err != nil {
		return nil, err
	}
	cfg, _ := profile(c)
	if !cfg.Ready() || cfg.ClientID != p.clientID || sha256.Sum256([]byte(cfg.ClientSecret)) != p.registration {
		return nil, gemini.ErrOAuthUnconfigured
	}
	proxyID := p.input.ProxyID
	if p.input.AccountID > 0 {
		a, err := s.st.GetProviderAccount(ctx, store.GeminiProvider, p.input.AccountID)
		if err != nil {
			return nil, err
		}
		if a == nil {
			return nil, ErrInvalidAccount
		}
		proxyID = a.ProxyID
	}
	proxy, err := s.proxy(ctx, proxyID)
	if err != nil {
		return nil, err
	}
	client, err := s.httpClient(proxy)
	if err != nil {
		return nil, ErrInvalidAccount
	}
	cred, err := p.flow.Exchange(ctx, client, redirect)
	if err != nil {
		return nil, &GrantError{err}
	}
	s.mu.Lock()
	delete(s.flows, flowID)
	s.mu.Unlock()
	private := fromOAuth(p.clientID, cred)
	if p.input.AccountID != 0 {
		if err = s.st.ReplaceGeminiGrant(ctx, p.input.AccountID, p.revision, private); err != nil {
			return nil, err
		}
		return s.st.GetProviderAccount(ctx, store.GeminiProvider, p.input.AccountID)
	}
	return s.st.CreateGeminiAccount(ctx, p.input.Name, proxyID, p.input.GroupIDs, private)
}

// GrantError wraps only the OAuth component's sanitized diagnostics, never raw
// storage/egress failures (which might contain a secret).
type GrantError struct{ error }

func (e *GrantError) Unwrap() error { return e.error }
