package pricing

import (
	"encoding/json"
	"strings"
	"time"
)

// March 1, 2027 00:00 Pacific is 08:00 UTC (before daylight saving time).
// The boundary is explicit so billing does not depend on the host's timezone.
var ultrafastPromotionEnd = time.Date(2027, 3, 1, 8, 0, 0, 0, time.UTC)

// BilledTier follows Magpie's sent/served precedence. Only the ChatGPT backend
// treats its generic "default" reply as unknown; OpenAI's API confirmation
// continues to override a requested priority or Ultrafast tier.
func BilledTier(sent, served, upstreamHost string) (string, string) {
	sent = strings.ToLower(strings.TrimSpace(sent))
	served = strings.ToLower(strings.TrimSpace(served))
	if strings.EqualFold(strings.TrimSpace(upstreamHost), "chatgpt.com") && (served == "default" || served == "auto") {
		served = ""
	}
	tier, source := served, "upstream"
	if tier == "" || tier == "auto" {
		tier, source = sent, "request"
	}
	if tier == "" || tier == "auto" {
		tier, source = "standard", "default"
	}
	if normalized, ok := normalizeTier(tier); ok {
		tier = normalized
	}
	return tier, source
}

// BilledTierFromDetails also handles older records that have no wire metadata.
// Empty pointers mean the wire explicitly omitted a tier; missing fields mean
// the legacy request/response columns are still the best available evidence.
func BilledTierFromDetails(sent, served, detailsJSON string) (string, string) {
	var metadata struct {
		SentTier     *string `json:"sent_tier"`
		ServedTier   *string `json:"served_tier"`
		UpstreamHost string  `json:"upstream_host"`
	}
	if json.Unmarshal([]byte(detailsJSON), &metadata) != nil {
		return BilledTier(sent, served, "")
	}
	if metadata.SentTier != nil {
		sent = *metadata.SentTier
	}
	if metadata.ServedTier != nil {
		served = *metadata.ServedTier
	}
	return BilledTier(sent, served, metadata.UpstreamHost)
}

// datedModelBase accepts a genuine, already-reached calendar date only. The
// caller still requires the base to be a known model, so an arbitrary suffix
// or a fabricated model never inherits a price.
func datedModelBase(model string) (string, bool) {
	model = normalizeModel(model)
	for _, format := range []string{"2006-01-02", "20060102", "060102"} {
		start := len(model) - len(format)
		if start < 2 || (model[start-1] != '-' && model[start-1] != '@') {
			continue
		}
		date, err := time.Parse(format, model[start:])
		if err != nil || date.Year() < 2000 || date.After(time.Now()) {
			continue
		}
		return model[:start-1], true
	}
	return "", false
}

func canonicalBuiltinModel(model string) string {
	model = normalizeModel(model)
	if _, ok := pricingRules[model]; ok {
		return model
	}
	if canonical, ok := modelAliases[model]; ok {
		return canonical
	}
	if base, ok := datedModelBase(model); ok {
		if _, known := pricingRules[base]; known {
			return base
		}
	}
	return model
}

func isDatedUltrafast(model string) bool {
	switch canonicalBuiltinModel(model) {
	case "gpt-6.2-astra", "gpt-6.2-sol":
		return true
	}
	return false
}

// APITierFactor describes the built-in API speed multiplier on the request's
// day. Models with independently configured prices should use LookupAt itself.
func APITierFactor(model, tier string, at time.Time) float64 {
	model = canonicalBuiltinModel(model)
	tier, _ = normalizeTier(tier)
	if tier == "ultrafast" && isDatedUltrafast(model) {
		if at.IsZero() {
			at = time.Now()
		}
		if at.Before(ultrafastPromotionEnd) {
			return 3
		}
		return 6
	}
	p, ok := pricingRules[model]
	if !ok || p.standard[0] == 0 {
		return 1
	}
	selected := p.standard
	switch tier {
	case "flex":
		selected = p.flex
	case "fast":
		selected = p.fast
	case "ultrafast":
		selected = p.ultrafast
	}
	if selected[0] == 0 {
		return 1
	}
	return float64(selected[0]) / float64(p.standard[0])
}

func subscriptionTierFactor(model, tier string) (float64, bool) {
	model = canonicalBuiltinModel(model)
	tier, _ = normalizeTier(tier)
	switch tier {
	case "fast":
		switch model {
		case "gpt-6.2-astra", "gpt-6.2-sol":
			return 2, true
		case "gpt-6.1-sol", "gpt-6.1-terra", "gpt-6-astra", "gpt-6-sol", "gpt-6-luna":
			return 2.5, true
		}
	case "ultrafast":
		switch model {
		case "gpt-6.2-astra", "gpt-6.2-sol":
			return 6, true
		case "gpt-6-astra", "gpt-6.1-sol":
			return 8, true
		}
	}
	return 1, false
}

// SubscriptionFactor is a ChatGPT included-usage multiplier, independent of
// the API promotion. SubscriptionCost preserves API pricing for unlisted tiers.
func SubscriptionFactor(model, tier string) float64 {
	factor, _ := subscriptionTierFactor(model, tier)
	return factor
}

// SubscriptionCost matches Magpie's quota calibration: standard API list
// prices multiplied by the plan's speed weight, where that weight is known.
// The returned base cost uses the same rates without long-context bands.
func (s *Snapshot) SubscriptionCost(model, tier string, at time.Time, input, cached, write, output int64) (cost, base int64, ok bool) {
	factor, weighted := subscriptionTierFactor(model, tier)
	lookupTier := tier
	if weighted {
		lookupTier = "standard"
	}
	r, _, known := s.LookupAt(model, lookupTier, nil, at)
	if !known || (weighted && !scaleRule(&r, factor)) {
		return 0, 0, false
	}
	cost, ok = Cost(r, input, cached, write, output)
	if !ok {
		return 0, 0, false
	}
	r.LongContextThreshold, r.LongContext, r.UnpricedLongContext = 0, nil, false
	base, ok = Cost(r, input, cached, write, output)
	return cost, base, ok
}
