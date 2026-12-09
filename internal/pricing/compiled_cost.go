package pricing

import (
	"math"
	"math/big"
	"math/bits"
	"time"
)

// CostCalculator compiles a Rule once for repeated exact valuations. It owns its
// integers and is immutable after construction, so callers may share it across
// the goroutines of one query. Cost remains the independent reference formula.
type CostCalculator struct {
	base         compiledCostBand
	long         *compiledCostBand
	threshold    int64
	strict       bool
	unpricedLong bool
}

type compiledCostBand struct {
	numerators  [4]big.Int
	denominator big.Int
	fastRates   [4]uint64
	fastDivisor uint64
	missing     uint8
	valid       bool
	fast        bool
}

// CompileCost snapshots both price bands. Invalid legacy rates remain invalid
// even for zero tokens; unknown exact rates are required only for used segments.
// A nested LongContext is intentionally not followed: Cost selects one band.
func CompileCost(rule Rule) *CostCalculator {
	c := &CostCalculator{
		base: compileCostBand(rule), threshold: rule.LongContextThreshold,
		strict: rule.ContextComparison == "gt", unpricedLong: rule.UnpricedLongContext,
	}
	if rule.LongContext != nil {
		band := compileCostBand(*rule.LongContext)
		c.long = &band
	}
	return c
}

func compileCostBand(rule Rule) compiledCostBand {
	rates, missing, valid := compiledRates(rule)
	band := compiledCostBand{valid: valid, missing: missing, fast: true}
	if !valid {
		return band
	}
	band.denominator = commonCostDenominator(rates)
	for i, rate := range rates {
		if rate == nil {
			continue
		}
		band.numerators[i].Quo(&band.denominator, rate.Denom())
		band.numerators[i].Mul(&band.numerators[i], rate.Num())
		band.fast = band.fast && band.numerators[i].IsUint64()
		band.fastRates[i] = band.numerators[i].Uint64()
	}
	band.fast = band.fast && band.denominator.IsUint64()
	band.fastDivisor = band.denominator.Uint64()
	return band
}

func compiledRates(rule Rule) ([4]*big.Rat, uint8, bool) {
	var rates [4]*big.Rat
	if rule.exactRates != nil {
		var missing uint8
		for i, rate := range rule.exactRates {
			if rate == nil {
				missing |= 1 << i
			}
		}
		return *rule.exactRates, missing, true
	}
	for i, legacy := range [4]float64{rule.Input, rule.CachedInput, rule.CacheWrite, rule.Output} {
		var ok bool
		rates[i], ok = decimal(legacy)
		if !ok {
			return rates, 0, false
		}
	}
	return rates, 0, true
}

func commonCostDenominator(rates [4]*big.Rat) big.Int {
	var denominator, gcd big.Int
	denominator.SetInt64(1)
	for _, rate := range rates {
		if rate == nil {
			continue
		}
		gcd.GCD(nil, nil, &denominator, rate.Denom())
		denominator.Quo(&denominator, &gcd)
		denominator.Mul(&denominator, rate.Denom())
	}
	return denominator
}

// Cost returns exactly the same rounded micro-USD and availability as Cost(rule,
// ...), including saturation of uncached input and overflow rejection.
func (c *CostCalculator) Cost(input, cached, write, output int64) (int64, bool) {
	tokens, valid := compiledCostTokens(input, cached, write, output)
	if c == nil || !valid {
		return 0, false
	}
	band := c.band(input)
	if band == nil {
		return 0, false
	}
	return band.cost(tokens)
}

// CostAndBase also values the same usage without a long-context band. The two
// availability flags are independent: an unpriced long band need not hide a
// known base price. A short-context request is calculated only once.
func (c *CostCalculator) CostAndBase(input, cached, write, output int64) (cost, base int64, costOK, baseOK bool) {
	tokens, valid := compiledCostTokens(input, cached, write, output)
	if c == nil || !valid {
		return 0, 0, false, false
	}
	base, baseOK = c.base.cost(tokens)
	band := c.band(input)
	if band == &c.base {
		return base, base, baseOK, baseOK
	}
	if band != nil {
		cost, costOK = band.cost(tokens)
	}
	return cost, base, costOK, baseOK
}

func compiledCostTokens(input, cached, write, output int64) ([4]int64, bool) {
	if input < 0 || cached < 0 || write < 0 || output < 0 {
		return [4]int64{}, false
	}
	uncached := input - min(input, cached)
	uncached -= min(uncached, write)
	return [4]int64{uncached, cached, write, output}, true
}

func (c *CostCalculator) band(input int64) *compiledCostBand {
	if c.threshold > 0 && (input > c.threshold || (input == c.threshold && !c.strict)) {
		if c.unpricedLong {
			return nil
		}
		if c.long != nil {
			return c.long
		}
	}
	return &c.base
}

func (b *compiledCostBand) cost(tokens [4]int64) (int64, bool) {
	if !b.valid {
		return 0, false
	}
	for i, count := range tokens {
		if count > 0 && b.missing&(1<<i) != 0 {
			return 0, false
		}
	}
	if b.fast {
		return b.cost128(tokens)
	}
	return b.costBig(tokens)
}

// A sum of four uint64 rate numerators times nonnegative int64 token counts
// normally fits in 128 bits. If it does not, division by a uint64 denominator
// cannot bring the result back into int64, so overflow is already certain.
func (b *compiledCostBand) cost128(tokens [4]int64) (int64, bool) {
	var hi, lo uint64
	for i, count := range tokens {
		productHi, productLo := bits.Mul64(b.fastRates[i], uint64(count))
		var carry uint64
		lo, carry = bits.Add64(lo, productLo, 0)
		hi, carry = bits.Add64(hi, productHi, carry)
		if carry != 0 {
			return 0, false
		}
	}
	if hi >= b.fastDivisor {
		return 0, false
	}
	quotient, remainder := bits.Div64(hi, lo, b.fastDivisor)
	roundUp := remainder >= b.fastDivisor/2+b.fastDivisor%2
	if quotient > math.MaxInt64 || (quotient == math.MaxInt64 && roundUp) {
		return 0, false
	}
	if roundUp {
		quotient++
	}
	return int64(quotient), true
}

func (b *compiledCostBand) costBig(tokens [4]int64) (int64, bool) {
	var total, product, countValue big.Int
	for i, count := range tokens {
		if count != 0 {
			product.Mul(&b.numerators[i], countValue.SetInt64(count))
			total.Add(&total, &product)
		}
	}
	var quotient, remainder big.Int
	quotient.QuoRem(&total, &b.denominator, &remainder)
	if remainder.Lsh(&remainder, 1).Cmp(&b.denominator) >= 0 {
		quotient.Add(&quotient, big.NewInt(1))
	}
	if !quotient.IsInt64() {
		return 0, false
	}
	return quotient.Int64(), true
}

// PriceTimeFactor is the time-dependent multiplier applied by LookupAt after
// alias resolution. It is a cache discriminator, not the model's speed price:
// explicitly configured prices and all other static tiers return one.
func (s *Snapshot) PriceTimeFactor(model, tier string, at time.Time) float64 {
	m, found := s.find(model)
	selected, valid := normalizeTier(tier)
	if !found || !valid || selected != "ultrafast" || !isDatedUltrafast(m.Model) {
		return 1
	}
	if m.Source == "builtin" {
		return APITierFactor(m.Model, selected, at) / 6
	}
	if m.Ultrafast == nil && m.Source == "external" && (m.SourceID == "models-dev" || m.SourceURL == "https://models.dev/api.json") {
		return APITierFactor(m.Model, selected, at)
	}
	return 1
}

// SubscriptionCalculator compiles the same API-list/plan-weight rule selected
// by SubscriptionCost. Cache it per model, tier and PriceTimeFactor within a
// query; no prices are cached across catalog snapshots.
func (s *Snapshot) SubscriptionCalculator(model, tier string, at time.Time) (*CostCalculator, bool) {
	factor, weighted := subscriptionTierFactor(model, tier)
	lookupTier := tier
	if weighted {
		lookupTier = "standard"
	}
	rule, _, known := s.LookupAt(model, lookupTier, nil, at)
	if !known || (weighted && !scaleRule(&rule, factor)) {
		return nil, false
	}
	return CompileCost(rule), true
}
