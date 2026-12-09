package pricing

import (
	"math"
	"math/big"
	"math/rand/v2"
	"sync"
	"testing"
	"time"
)

type costTokens [4]int64

func assertCompiledCost(t *testing.T, rule Rule, calculator *CostCalculator, tokens costTokens) {
	t.Helper()
	want, wantOK := Cost(rule, tokens[0], tokens[1], tokens[2], tokens[3])
	baseRule := rule
	baseRule.LongContextThreshold, baseRule.LongContext, baseRule.UnpricedLongContext = 0, nil, false
	wantBase, wantBaseOK := Cost(baseRule, tokens[0], tokens[1], tokens[2], tokens[3])
	got, gotOK := calculator.Cost(tokens[0], tokens[1], tokens[2], tokens[3])
	if got != want || gotOK != wantOK {
		t.Fatalf("tokens=%v Cost=(%d,%v), reference=(%d,%v)", tokens, got, gotOK, want, wantOK)
	}
	cost, base, costOK, baseOK := calculator.CostAndBase(tokens[0], tokens[1], tokens[2], tokens[3])
	if cost != want || costOK != wantOK || base != wantBase || baseOK != wantBaseOK {
		t.Fatalf("tokens=%v pair=(%d,%d,%v,%v), reference=(%d,%d,%v,%v)", tokens,
			cost, base, costOK, baseOK, want, wantBase, wantOK, wantBaseOK)
	}
}

func compiledTokenCases(threshold int64) []costTokens {
	return []costTokens{
		{}, {1, 0, 0, 0}, {3, 1, 1, 1}, {0, 1, 1, 1}, {1, 2, 2, 0},
		{threshold - 1, 0, 0, 7}, {threshold, threshold / 2, 3, 13}, {threshold + 1, 0, 0, 3},
		{9_007_199_254_740_993, 0, 0, 0}, {math.MaxInt64, math.MaxInt64, math.MaxInt64, math.MaxInt64},
		{math.MaxInt64, 0, 0, 1}, {-1, 0, 0, 0}, {0, -1, 0, 0}, {0, 0, -1, 0}, {0, 0, 0, -1},
	}
}

func TestCompiledCostCatalogAndTiersMatchReference(t *testing.T) {
	snapshot := BuiltinSnapshot()
	for _, model := range snapshot.Models() {
		for _, tier := range []string{"standard", "flex", "fast", "ultrafast"} {
			for _, at := range compiledPriceDates() {
				assertCompiledCatalogRule(t, snapshot, model.Model, tier, at)
			}
		}
	}
}

func compiledPriceDates() []time.Time {
	return []time.Time{
		time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC),
		time.Date(2027, 3, 1, 7, 59, 59, 0, time.UTC),
		time.Date(2027, 3, 1, 8, 0, 0, 0, time.UTC),
	}
}

func assertCompiledCatalogRule(t *testing.T, snapshot *Snapshot, model, tier string, at time.Time) {
	t.Helper()
	for _, factor := range []float64{1, 0.12345678901234568} {
		rule, _, known := snapshot.LookupAt(model, tier, map[string]float64{model: factor}, at)
		if !known {
			continue
		}
		calculator := CompileCost(rule)
		for _, tokens := range compiledTokenCases(rule.LongContextThreshold) {
			assertCompiledCost(t, rule, calculator, tokens)
		}
	}
	assertCompiledSubscriptionRule(t, snapshot, model, tier, at)
}

func assertCompiledSubscriptionRule(t *testing.T, snapshot *Snapshot, model, tier string, at time.Time) {
	t.Helper()
	calculator, known := snapshot.SubscriptionCalculator(model, tier, at)
	if !known {
		return
	}
	for _, tokens := range compiledTokenCases(longContextThreshold) {
		want, wantBase, wantOK := snapshot.SubscriptionCost(model, tier, at, tokens[0], tokens[1], tokens[2], tokens[3])
		got, base, costOK, baseOK := calculator.CostAndBase(tokens[0], tokens[1], tokens[2], tokens[3])
		if wantOK != (costOK && baseOK) || (wantOK && (got != want || base != wantBase)) {
			t.Fatalf("subscription %s/%s at %s tokens=%v: got=(%d,%d,%v,%v), reference=(%d,%d,%v)",
				model, tier, at, tokens, got, base, costOK, baseOK, want, wantBase, wantOK)
		}
	}
}

func TestCompiledCostUnknownSubscription(t *testing.T) {
	for _, pair := range [][2]string{{"unknown-model", "standard"}, {"gpt-6.1-sol", "unknown-tier"}} {
		if calculator, ok := BuiltinSnapshot().SubscriptionCalculator(pair[0], pair[1], compiledPriceDates()[0]); ok || calculator != nil {
			t.Fatalf("unknown subscription %v got a calculator", pair)
		}
	}
}

func TestCompiledPriceTimeFactorResolvesAliasesAndStaticPrices(t *testing.T) {
	for _, tc := range []struct {
		source, sourceID, sourceURL string
		withoutUltra                bool
		before, after               float64
	}{
		{"builtin", "", "", false, 0.5, 1},
		{"external", "models-dev", "", true, 3, 6},
		{"external", "", "https://models.dev/api.json", true, 3, 6},
		{"external", "models-dev", "", false, 1, 1},
		{"manual", "", "", false, 1, 1},
		{"external", "other", "", true, 1, 1},
	} {
		model, _ := BuiltinSnapshot().ResolveModel("gpt-6.2-sol")
		model.Source, model.SourceID, model.SourceURL = tc.source, tc.sourceID, tc.sourceURL
		model.Aliases = []string{"custom-promo-alias"}
		if tc.withoutUltra {
			model.Ultrafast, model.LongUltrafast = nil, nil
		}
		snapshot, err := NewSnapshot("alias-test", []ModelPrice{model})
		if err != nil {
			t.Fatal(err)
		}
		assertCompiledPriceTimeFactors(t, snapshot, tc.before, tc.after)
	}
}

func assertCompiledPriceTimeFactors(t *testing.T, snapshot *Snapshot, before, after float64) {
	t.Helper()
	dates := compiledPriceDates()
	for _, name := range []string{"gpt-6.2-sol", "custom-promo-alias"} {
		if got := snapshot.PriceTimeFactor(name, "ultrafast", dates[1]); got != before {
			t.Errorf("%s promotion factor=%v, want %v", name, got, before)
		}
		if got := snapshot.PriceTimeFactor(name, "ultrafast", dates[2]); got != after {
			t.Errorf("%s normal factor=%v, want %v", name, got, after)
		}
		if got := snapshot.PriceTimeFactor(name, "priority", dates[1]); got != 1 {
			t.Errorf("static tier factor=%v, want 1", got)
		}
	}
}

func exactCostRule(input, cached, write, output string) Rule {
	rule := Rule{exactRates: &[4]*big.Rat{}}
	for i, value := range [4]string{input, cached, write, output} {
		if value != "" {
			rule.exactRates[i], _ = new(big.Rat).SetString(value)
		}
	}
	return rule
}

func compiledEdgeRules() []Rule {
	return []Rule{
		{}, {Input: 1}, {Input: 0.5}, {Input: 0.49999999999999994},
		{Input: 0.1, CachedInput: 0.2, CacheWrite: 0.3, Output: 0.4},
		{Input: -1}, {CachedInput: math.NaN()}, {CacheWrite: math.Inf(1)}, {Output: math.Inf(-1)},
		{Input: math.MaxFloat64}, {Input: math.SmallestNonzeroFloat64},
		exactCostRule("0.000000000000000001", "", "0", "1.234567890123456789"),
		exactCostRule("1/1000000000000000000000000000000000000", "2/3", "", "1/7"),
		exactCostRule("18446744073709551615", "18446744073709551615", "18446744073709551615", "18446744073709551615"),
		exactCostRule("18446744073709551617/2", "0", "0", "0"),
		exactCostRule("9223372036854775807.499999999999999999", "0", "0", "0"),
		exactCostRule("9223372036854775807.5", "0", "0", "0"),
		exactCostRule("-1/3", "1/7", "0", "-2"),
		{Input: math.NaN(), LongContextThreshold: 1, LongContext: &Rule{Input: 2}},
		{Input: 2, LongContextThreshold: 2, LongContext: &Rule{Input: 3}},
		{Input: 2, LongContextThreshold: 2, ContextComparison: "gt", LongContext: &Rule{Input: 3}},
		{Input: 2, LongContextThreshold: 2, ContextComparison: "gte", LongContext: &Rule{Input: 3}},
		{Input: 2, LongContextThreshold: 2},
		{Input: 2, LongContextThreshold: 2, UnpricedLongContext: true, LongContext: &Rule{Input: 3}},
		{Input: 2, LongContextThreshold: 1, LongContext: &Rule{Input: 3, LongContextThreshold: 1, LongContext: &Rule{Input: 99}}},
	}
}

func TestCompiledCostPrecisionMissingRatesAndOverflow(t *testing.T) {
	for _, rule := range compiledEdgeRules() {
		calculator := CompileCost(rule)
		for _, tokens := range compiledTokenCases(rule.LongContextThreshold) {
			assertCompiledCost(t, rule, calculator, tokens)
		}
	}
}

func TestCompiledCostRandomUsageMatchesReference(t *testing.T) {
	random := rand.New(rand.NewPCG(71, 913))
	for _, rule := range compiledEdgeRules() {
		calculator := CompileCost(rule)
		for range 120 {
			tokens := costTokens{random.Int64N(1_000_000), random.Int64N(1_000_000), random.Int64N(1_000_000), random.Int64N(1_000_000)}
			assertCompiledCost(t, rule, calculator, tokens)
		}
	}
}

func TestCompiledCostOwnsRatesAndSupportsConcurrentReuse(t *testing.T) {
	rule := exactCostRule("1/1000000000000000000000000000000000000", "2/3", "0", "1/7")
	calculator := CompileCost(rule)
	tokens := costTokens{918_271, 71_391, 0, 11_941}
	want, wantOK := Cost(rule, tokens[0], tokens[1], tokens[2], tokens[3])
	rule.exactRates[0].SetInt64(99)
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			for range 100 {
				got, base, ok, baseOK := calculator.CostAndBase(tokens[0], tokens[1], tokens[2], tokens[3])
				if got != want || base != want || ok != wantOK || baseOK != wantOK {
					t.Errorf("immutable concurrent cost=(%d,%d,%v,%v), want=(%d,%v)", got, base, ok, baseOK, want, wantOK)
					return
				}
			}
		})
	}
	workers.Wait()
}

func TestCompiledCommonCostHasNoPerRequestAllocations(t *testing.T) {
	rule, _, _ := BuiltinSnapshot().Lookup("gpt-6.1-sol", "fast", nil)
	calculator := CompileCost(rule)
	allocations := testing.AllocsPerRun(100, func() {
		_, _, _, _ = calculator.CostAndBase(18_000, 7_000, 0, 1_000)
	})
	if allocations != 0 {
		t.Fatalf("compiled common price allocated %.1f times per request", allocations)
	}
}

func BenchmarkCostAndBaseCompiled(b *testing.B) {
	rule, _, _ := BuiltinSnapshot().Lookup("gpt-6.1-sol", "fast", nil)
	calculator := CompileCost(rule)
	b.ReportAllocs()
	for b.Loop() {
		_, _, _, _ = calculator.CostAndBase(18_000, 7_000, 0, 1_000)
	}
}

func BenchmarkCostAndBaseReference(b *testing.B) {
	rule, _, _ := BuiltinSnapshot().Lookup("gpt-6.1-sol", "fast", nil)
	base := rule
	base.LongContextThreshold, base.LongContext, base.UnpricedLongContext = 0, nil, false
	b.ReportAllocs()
	for b.Loop() {
		_, _ = Cost(rule, 18_000, 7_000, 0, 1_000)
		_, _ = Cost(base, 18_000, 7_000, 0, 1_000)
	}
}
