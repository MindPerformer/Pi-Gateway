package modelpricing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"pi-gateway/internal/pricing"
)

func trustedHost(source Source, host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, h := range source.TrustedHosts {
		if strings.EqualFold(strings.TrimSuffix(h, "."), host) {
			return true
		}
	}
	return false
}
func validateSource(source *Source) error {
	if source.ID == "" || len(source.ID) > 128 || source.ID == "import" || strings.ContainsAny(source.ID, "/\\ \r\n\x00") {
		return fmt.Errorf("invalid or reserved source id")
	}
	if len(source.Name) > 256 {
		return fmt.Errorf("source name too long")
	}
	if source.Format != "standard" && source.Format != "models_dev" {
		return fmt.Errorf("format must be standard or models_dev")
	}
	if source.IntervalHours == 0 {
		source.IntervalHours = 24
	}
	if source.IntervalHours < 1 || source.IntervalHours > 8760 {
		return fmt.Errorf("interval_hours must be 1..8760")
	}
	if source.ProxyID < 0 {
		return fmt.Errorf("invalid proxy_id")
	}
	if len(source.TrustedHosts) > 32 {
		return fmt.Errorf("too many trusted hosts")
	}
	for _, h := range source.TrustedHosts {
		if h == "" || strings.ContainsAny(h, "/*:@?#\\ \r\n") {
			if net.ParseIP(h) == nil {
				return fmt.Errorf("trusted_hosts must contain exact hostnames or IP addresses")
			}
		}
	}
	_, err := validateURL(*source, source.URL)
	return err
}
func validateURL(source Source, raw string) (*url.URL, error) {
	if len(raw) > 4096 {
		return nil, fmt.Errorf("source URL too long")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return nil, fmt.Errorf("source URL must be HTTPS without credentials or fragment")
	}
	if source.ProxyID != 0 && !trustedHost(source, u.Hostname()) {
		return nil, fmt.Errorf("proxy resolves destinations remotely: every destination must be explicitly listed in trusted_hosts")
	}
	return u, nil
}

var nonPublicPrefixes = func() []netip.Prefix {
	out := []netip.Prefix{}
	for _, s := range []string{"0.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4", "2001:db8::/32", "2001::/32", "2002::/16", "64:ff9b::/96"} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

func publicIP(ip net.IP) bool {
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	a, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	a = a.Unmap()
	if a.Is6() && !netip.MustParsePrefix("2000::/3").Contains(a) {
		return false
	}
	for _, p := range nonPublicPrefixes {
		if p.Contains(a) {
			return false
		}
	}
	return true
}
func resolvedAddresses(ctx context.Context, source Source, host string) ([]net.IPAddr, error) {
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("source DNS lookup failed")
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("source DNS returned no addresses")
	}
	for _, ip := range ips {
		if !trustedHost(source, host) && !publicIP(ip.IP) {
			return nil, fmt.Errorf("source resolves to a non-public address; trusted_hosts is an explicit network trust exemption")
		}
	}
	return ips, nil
}
func (s *Service) sourceClient(ctx context.Context, source Source) (*http.Client, error) {
	proxyURL := ""
	if source.ProxyID != 0 {
		p, err := s.store.GetProxy(ctx, source.ProxyID)
		if err != nil {
			return nil, err
		}
		if p == nil {
			return nil, fmt.Errorf("proxy not found")
		}
		proxyURL = p.URL
	}
	base, err := s.factory.HTTPClient(proxyURL)
	if err != nil {
		return nil, err
	}
	client := *base
	client.Timeout = 30 * time.Second
	client.Jar = nil
	transport, ok := base.Transport.(*http.Transport)
	if !ok {
		return nil, fmt.Errorf("unsupported pricing transport")
	}
	t := transport.Clone()
	t.MaxResponseHeaderBytes = 64 << 10
	client.Transport = t
	if source.ProxyID == 0 {
		t.Proxy = nil
		t.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			ips, err := resolvedAddresses(ctx, source, host)
			if err != nil {
				return nil, err
			}
			var last error
			for _, ip := range ips {
				d := net.Dialer{Timeout: 10 * time.Second}
				conn, e := d.DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
				if e == nil {
					return conn, nil
				}
				last = e
			}
			return nil, last
		}
		client.Transport = t
	}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return fmt.Errorf("too many source redirects")
		}
		if _, err := validateURL(source, req.URL.String()); err != nil {
			return err
		}
		if source.ProxyID == 0 {
			if _, err := resolvedAddresses(req.Context(), source, req.URL.Hostname()); err != nil {
				return err
			}
		}
		if len(via) > 0 && req.URL.Host != via[0].URL.Host {
			req.Header.Del("If-None-Match")
			req.Header.Del("If-Modified-Since")
		}
		return nil
	}
	return &client, nil
}

type fetched struct {
	Models         []pricing.ModelPrice
	Warnings       map[string][]string
	ETag, Modified string
	NotModified    bool
}

func (s *Service) fetch(ctx context.Context, source Source, conditional bool) (*fetched, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	u, err := validateURL(source, source.URL)
	if err != nil {
		return nil, err
	}
	// Proxy destinations are explicitly trusted, not falsely claimed to be locally DNS-pinned.
	if source.ProxyID == 0 {
		if _, err = resolvedAddresses(ctx, source, u.Hostname()); err != nil {
			return nil, err
		}
	}
	client, err := s.sourceClient(ctx, source)
	if err != nil {
		return nil, err
	}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source.URL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", "pi-gateway-pricing/1")
	if conditional {
		if source.ETag != "" {
			req.Header.Set("If-None-Match", source.ETag)
		}
		if source.LastModified != "" {
			req.Header.Set("If-Modified-Since", source.LastModified)
		}
	}
	response, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("pricing source request failed")
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotModified && conditional {
		return &fetched{NotModified: true}, nil
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("pricing source returned HTTP %d", response.StatusCode)
	}
	if response.Header.Get("Content-Encoding") != "" && response.Header.Get("Content-Encoding") != "identity" {
		return nil, fmt.Errorf("unexpected source compression")
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, MaxDocumentBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read pricing source failed")
	}
	if len(raw) > MaxDocumentBytes {
		return nil, fmt.Errorf("source exceeds 16 MiB")
	}
	var out *fetched
	if source.Format == "models_dev" {
		out, err = parseModelsDev(raw)
	} else {
		var document StandardPriceFile
		err = json.Unmarshal(raw, &document)
		if err == nil {
			out, err = parseStandard(document)
		}
	}
	if err != nil {
		return nil, err
	}
	if len(out.Models) == 0 {
		return nil, fmt.Errorf("source contains no usable models")
	}
	out.ETag = response.Header.Get("ETag")
	out.Modified = response.Header.Get("Last-Modified")
	return out, nil
}
func parseStandard(document StandardPriceFile) (*fetched, error) {
	if document.SchemaVersion != 1 || document.Currency != "USD" || document.Unit != "per_million_tokens" {
		return nil, fmt.Errorf("expected schema_version=1, currency=USD, unit=per_million_tokens")
	}
	if len(document.Models) == 0 || len(document.Models) > MaxModels {
		return nil, fmt.Errorf("models must contain 1..%d entries", MaxModels)
	}
	seen := map[string]bool{}
	out := &fetched{Models: make([]pricing.ModelPrice, len(document.Models)), Warnings: map[string][]string{}}
	for i, m := range document.Models {
		m = clonePrice(m)
		out.Models[i] = m
		if !validModelID(m.Model) {
			return nil, fmt.Errorf("invalid model identifier")
		}
		if seen[m.Model] {
			return nil, fmt.Errorf("duplicate model %s", m.Model)
		}
		seen[m.Model] = true
		if err := pricing.ValidateModel(m); err != nil {
			return nil, err
		}
		out.Warnings[m.Model] = missingWarnings(m)
	}
	return out, nil
}
func missingWarnings(m pricing.ModelPrice) []string {
	out := []string{}
	if m.Disabled {
		out = append(out, "price is disabled; automatic apply is forbidden")
	}
	if m.Standard == nil {
		out = append(out, "standard tier is absent")
	}
	for name, r := range map[string]*pricing.DecimalRates{"standard": m.Standard, "flex": m.Flex, "fast": m.Fast, "ultrafast": m.Ultrafast, "long_standard": m.LongStandard, "long_flex": m.LongFlex, "long_fast": m.LongFast, "long_ultrafast": m.LongUltrafast} {
		if r == nil {
			continue
		}
		for field, value := range map[string]string{"input": r.Input, "cached_input": r.CachedInput, "cache_write": r.CacheWrite, "output": r.Output} {
			if value == "" {
				out = append(out, name+"."+field+" is unknown")
			}
		}
	}
	sort.Strings(out)
	return out
}

type modelsDevCost map[string]json.RawMessage

type modelsDevContext struct {
	above int64
	rates *pricing.DecimalRates
}

// models.dev prices and context thresholds are decimal source values. Keep the
// rates exact through context/service-tier scaling rather than round-trip them
// through float64. An omitted cache price is zero, as in Magpie's catalog.
func modelsDevRates(cost modelsDevCost, fallback *pricing.DecimalRates) (*pricing.DecimalRates, error) {
	rates := &pricing.DecimalRates{CachedInput: "0", CacheWrite: "0"}
	if fallback != nil {
		*rates = *fallback
	}
	for field, dst := range map[string]*string{"input": &rates.Input, "output": &rates.Output, "cache_read": &rates.CachedInput, "cache_write": &rates.CacheWrite} {
		value, present := cost[field]
		if !present || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			continue
		}
		var number json.Number
		if err := json.Unmarshal(value, &number); err != nil {
			return nil, fmt.Errorf("invalid models.dev cost %s", field)
		}
		text := number.String()
		if len(text) > 80 {
			return nil, fmt.Errorf("models.dev cost exceeds precision limit")
		}
		if i := strings.IndexAny(text, "eE"); i >= 0 {
			exponent, err := strconv.Atoi(text[i+1:])
			if err != nil || exponent < -36 || exponent > 36 {
				return nil, fmt.Errorf("models.dev cost exceeds precision limit")
			}
		}
		rat, ok := new(big.Rat).SetString(text)
		if !ok || rat.Sign() < 0 {
			return nil, fmt.Errorf("invalid models.dev cost %s", field)
		}
		var err error
		*dst, err = modelsDevDecimal(rat)
		if err != nil {
			return nil, err
		}
	}
	return rates, nil
}

func modelsDevDecimal(value *big.Rat) (string, error) {
	text := value.FloatString(18)
	converted, _ := new(big.Rat).SetString(text)
	if converted.Cmp(value) != 0 {
		return "", fmt.Errorf("models.dev cost exceeds exact decimal precision")
	}
	return strings.TrimRight(strings.TrimRight(text, "0"), "."), nil
}

// Some sources publish a modality-specific alias even when it is
// numerically the same as the aggregate input rate (e.g. GPT-6.3 Astra).
// This is representable by our token price table. Different or malformed
// modality rates still require review; never substitute them for input.
func modelsDevCostWarnings(cost modelsDevCost, rates *pricing.DecimalRates, structural ...string) []string {
	var warnings []string
	for field, raw := range cost {
		switch field {
		case "input", "output", "cache_read", "cache_write":
			continue
		case "input_audio":
			if audio, err := modelsDevRates(modelsDevCost{"input": raw}, nil); err == nil &&
				audio.Input != "" && audio.Input == rates.Input {
				continue
			}
		}
		if !slices.Contains(structural, field) {
			warnings = append(warnings, "unsupported models.dev cost field: "+field)
		}
	}
	return warnings
}

func modelsDevContexts(cost modelsDevCost, base *pricing.DecimalRates) ([]modelsDevContext, []string, error) {
	var contexts []modelsDevContext
	warnings := modelsDevCostWarnings(cost, base, "tiers", "context_over_200k")
	if tiers, present := cost["tiers"]; present {
		var entries []modelsDevCost
		if err := json.Unmarshal(tiers, &entries); err != nil {
			return nil, nil, fmt.Errorf("invalid models.dev context tiers")
		}
		for _, entry := range entries {
			var tier struct {
				Type string `json:"type"`
				Size int64  `json:"size"`
			}
			if err := json.Unmarshal(entry["tier"], &tier); err != nil || tier.Size <= 0 || tier.Type != "context" {
				return nil, nil, fmt.Errorf("invalid or unsupported models.dev context tier")
			}
			rates, err := modelsDevRates(entry, base)
			if err != nil {
				return nil, nil, err
			}
			warnings = append(warnings, modelsDevCostWarnings(entry, rates, "tier")...)
			contexts = append(contexts, modelsDevContext{above: tier.Size, rates: rates})
		}
	} else if legacy, present := cost["context_over_200k"]; present && !bytes.Equal(bytes.TrimSpace(legacy), []byte("null")) {
		// Current catalogs also carry this compatibility field beside tiers;
		// tiers is authoritative (the real boundary may be 272K, not 200K).
		var entry modelsDevCost
		if err := json.Unmarshal(legacy, &entry); err != nil {
			return nil, nil, fmt.Errorf("invalid models.dev legacy context price")
		}
		rates, err := modelsDevRates(entry, base)
		if err != nil {
			return nil, nil, err
		}
		warnings = append(warnings, modelsDevCostWarnings(entry, rates)...)
		contexts = append(contexts, modelsDevContext{above: 200000, rates: rates})
	}
	sort.Slice(contexts, func(i, j int) bool { return contexts[i].above < contexts[j].above })
	return contexts, warnings, nil
}

// A mode with no explicit context price inherits the standard context premium,
// scaled independently for input, cache and output. Modes need not use a single
// multiplier across all four rates.
func modelsDevLongRates(base, long, mode *pricing.DecimalRates) (*pricing.DecimalRates, error) {
	result := &pricing.DecimalRates{}
	fields := []struct {
		base, long, mode string
		dst              *string
	}{
		{base.Input, long.Input, mode.Input, &result.Input},
		{base.Output, long.Output, mode.Output, &result.Output},
		{base.CachedInput, long.CachedInput, mode.CachedInput, &result.CachedInput},
		{base.CacheWrite, long.CacheWrite, mode.CacheWrite, &result.CacheWrite},
	}
	for _, field := range fields {
		if field.base == "" || field.long == "" || field.mode == "" {
			continue
		}
		baseRate, _ := new(big.Rat).SetString(field.base)
		longRate, _ := new(big.Rat).SetString(field.long)
		modeRate, _ := new(big.Rat).SetString(field.mode)
		if baseRate.Sign() > 0 {
			longRate.Mul(longRate, new(big.Rat).Quo(modeRate, baseRate))
		}
		var err error
		*field.dst, err = modelsDevDecimal(longRate)
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

func parseModelsDev(raw []byte) (*fetched, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("invalid models.dev JSON")
	}
	provider, ok := root["openai"]
	if !ok {
		return nil, fmt.Errorf("models.dev OpenAI provider is absent")
	}
	var p struct {
		Models map[string]json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(provider, &p); err != nil {
		return nil, err
	}
	if len(p.Models) > MaxModels {
		return nil, fmt.Errorf("too many models")
	}
	out := &fetched{Models: []pricing.ModelPrice{}, Warnings: map[string][]string{}}
	seen := map[string]bool{}
	for id, data := range p.Models {
		var entry struct {
			ID           string        `json:"id"`
			Name         string        `json:"name"`
			Cost         modelsDevCost `json:"cost"`
			Experimental struct {
				Modes map[string]struct {
					Cost     modelsDevCost `json:"cost"`
					Provider struct {
						Body struct {
							ServiceTier string `json:"service_tier"`
						} `json:"body"`
					} `json:"provider"`
				} `json:"modes"`
			} `json:"experimental"`
		}
		if err := json.Unmarshal(data, &entry); err != nil {
			return nil, err
		}
		if entry.ID != "" {
			id = entry.ID
		}
		if !validModelID(id) {
			return nil, fmt.Errorf("invalid models.dev model")
		}
		if seen[id] {
			return nil, fmt.Errorf("duplicate models.dev model %s", id)
		}
		seen[id] = true
		if entry.Cost == nil {
			continue
		}
		standard, err := modelsDevRates(entry.Cost, nil)
		if err != nil {
			return nil, err
		}
		contexts, warnings, err := modelsDevContexts(entry.Cost, standard)
		if err != nil {
			return nil, err
		}
		m := pricing.ModelPrice{Model: id, Name: entry.Name, Standard: standard, ContextMode: "same", ContextComparison: "gt", Source: "external"}
		if len(contexts) > 0 {
			m.ContextMode, m.ContextThreshold, m.LongStandard = "custom", contexts[0].above, contexts[0].rates
		}
		unsupportedContext := len(contexts) > 1
		for name, mode := range entry.Experimental.Modes {
			if mode.Cost == nil {
				continue
			}
			tier := strings.ToLower(strings.TrimSpace(mode.Provider.Body.ServiceTier))
			var short, long **pricing.DecimalRates
			switch tier {
			case "priority", "fast":
				short, long = &m.Fast, &m.LongFast
			case "flex":
				short, long = &m.Flex, &m.LongFlex
			case "ultrafast":
				short, long = &m.Ultrafast, &m.LongUltrafast
			default:
				// Reasoning modes, such as Pro, do not select a service tier.
				continue
			}
			if *short != nil {
				return nil, fmt.Errorf("duplicate models.dev service tier %s", tier)
			}
			*short, err = modelsDevRates(mode.Cost, nil)
			if err != nil {
				return nil, err
			}
			modeContexts, modeWarnings, err := modelsDevContexts(mode.Cost, *short)
			if err != nil {
				return nil, err
			}
			for _, warning := range modeWarnings {
				warnings = append(warnings, name+": "+warning)
			}
			if len(modeContexts) > 0 {
				if m.ContextThreshold == 0 {
					m.ContextMode, m.ContextThreshold = "custom", modeContexts[0].above
					m.LongStandard = standard
				}
				if len(modeContexts) > 1 || modeContexts[0].above != m.ContextThreshold {
					unsupportedContext = true
					if modeContexts[0].above < m.ContextThreshold {
						m.ContextThreshold = modeContexts[0].above
					}
				}
				*long = modeContexts[0].rates
			}
		}
		if unsupportedContext {
			// The gateway has one shared context boundary. Do not silently
			// flatten a future catalog with multiple or tier-specific bands.
			m.ContextMode = "unpriced"
			warnings = append(warnings, "multiple models.dev context boundaries require review")
		} else if m.LongStandard != nil {
			for _, pair := range [][2]**pricing.DecimalRates{{&m.Flex, &m.LongFlex}, {&m.Fast, &m.LongFast}, {&m.Ultrafast, &m.LongUltrafast}} {
				if *pair[0] != nil && *pair[1] == nil {
					*pair[1], err = modelsDevLongRates(standard, m.LongStandard, *pair[0])
					if err != nil {
						return nil, err
					}
				}
			}
		}
		if err := pricing.ValidateModel(m); err != nil {
			return nil, err
		}
		warnings = append(warnings, missingWarnings(m)...)
		sort.Strings(warnings)
		out.Models = append(out.Models, m)
		out.Warnings[id] = warnings
	}
	sort.Slice(out.Models, func(i, j int) bool { return out.Models[i].Model < out.Models[j].Model })
	return out, nil
}
func hashValue(v any) string { sum := sha256.Sum256(encode(v)); return hex.EncodeToString(sum[:]) }
func sourceHash(s Source) string {
	return hashValue(struct {
		URL, Format string
		ProxyID     int64
		Trusted     []string
	}{s.URL, s.Format, s.ProxyID, s.TrustedHosts})
}
