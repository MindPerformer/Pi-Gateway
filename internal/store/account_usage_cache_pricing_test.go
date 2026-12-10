package store_test

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"pi-gateway/internal/modelpricing"
	"pi-gateway/internal/pricing"
	"pi-gateway/internal/store"
)

// Exercise the real model-pricing factory, including the catalog-pointer race:
// the caller captures its cache key before UsagePricing pins its own snapshot.
func TestAccountUsageCachePricingChangesWhilePinning(t *testing.T) {
	for _, change := range []string{"catalog", "remote settings", "local settings", "provider epoch"} {
		t.Run(change, func(t *testing.T) {
			fixture := newAccountPricePinFixture(t)
			first := fixture.cached(t)
			seedAccountPricePinUsage(t, fixture.writer, 200)
			fixture.pause.Store(true)
			result := make(chan accountPricePinResult, 1)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			go func() {
				value, err := fixture.reader.LoadCachedAccountUsageSnapshot(ctx, 42, 0, fixture.key(), nil, fixture.key)
				result <- accountPricePinResult{value, err}
			}()
			select {
			case <-fixture.entered:
			case <-ctx.Done():
				t.Fatal("usage price factory was not reached")
			}
			fixture.change(t, change)
			close(fixture.resume)
			got := <-result
			if got.err != nil {
				t.Fatal(got.err)
			}
			want, err := fixture.reader.LoadAccountUsageSnapshot(t.Context(), 42, 0, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got.value.Cost != want.Cost || got.value.Cost.CostMicros != 4_000_000 {
				t.Fatalf("mixed old history with new delta prices: got=%+v want=%+v", got.value.Cost, want.Cost)
			}
			if first.Cost.CostMicros != 1_000_000 || fixture.cached(t).Cost != want.Cost {
				t.Fatal("price change mutated an old response or contaminated the next generation")
			}
		})
	}
}

type accountPricePinResult struct {
	value *store.AccountUsageSnapshot
	err   error
}

type accountPricePinFixture struct {
	reader, writer  *store.Store
	prices          *modelpricing.Service
	pause           atomic.Bool
	factor          atomic.Int64
	entered, resume chan struct{}
}

func newAccountPricePinFixture(t *testing.T) *accountPricePinFixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pricing-pin.db")
	reader, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	writer, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	prices, err := modelpricing.New(t.Context(), reader, modelpricing.Options{})
	if err != nil {
		t.Fatal(err)
	}
	f := &accountPricePinFixture{reader: reader, writer: writer, prices: prices, entered: make(chan struct{}), resume: make(chan struct{})}
	f.factor.Store(1)
	f.setCatalog(t, "1")
	reader.SetUsagePricing(f.pin)
	seedAccountPricePinUsage(t, writer, 100)
	return f
}

func (f *accountPricePinFixture) key() store.AccountUsageSnapshotKey {
	return store.AccountUsageSnapshotKey{Prices: f.prices.Snapshot()}
}

func (f *accountPricePinFixture) pin(ctx context.Context) (store.UsagePriceFunc, error) {
	if f.pause.CompareAndSwap(true, false) {
		close(f.entered)
		select {
		case <-f.resume:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	price, err := f.prices.UsagePricing(ctx)
	if err != nil {
		return nil, err
	}
	factor := f.factor.Load()
	return func(r store.UsageRecord) store.UsageValuation {
		v := price(r)
		if v.CostMicros != nil {
			cost := *v.CostMicros * factor
			v.CostMicros = &cost
		}
		if v.BaseCostMicros != nil {
			base := *v.BaseCostMicros * factor
			v.BaseCostMicros = &base
		}
		return v
	}, nil
}

func (f *accountPricePinFixture) cached(t *testing.T) *store.AccountUsageSnapshot {
	t.Helper()
	value, err := f.reader.LoadCachedAccountUsageSnapshot(t.Context(), 42, 0, f.key(), nil, f.key)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func (f *accountPricePinFixture) change(t *testing.T, change string) {
	t.Helper()
	switch change {
	case "catalog":
		f.setCatalog(t, "2")
	case "provider epoch":
		f.factor.Store(2)
		f.reader.SetUsagePricing(f.pin)
	default:
		writer := f.writer
		if change == "local settings" {
			writer = f.reader
		}
		settings, err := writer.LoadSettings(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		settings.PricingOverridesJSON = `{"cache-pin-race":2}`
		if err := writer.SaveSettings(t.Context(), settings); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *accountPricePinFixture) setCatalog(t *testing.T, input string) {
	t.Helper()
	model := pricing.ModelPrice{Model: "cache-pin-race", ContextMode: "same", Standard: &pricing.DecimalRates{
		Input: input, CachedInput: "0", CacheWrite: "0", Output: "0"}}
	if _, err := f.prices.SaveManual(t.Context(), f.prices.Revision(), model, "test"); err != nil {
		t.Fatal(err)
	}
}

func seedAccountPricePinUsage(t *testing.T, s *store.Store, started int64) {
	t.Helper()
	input, zero, recorded := int64(1_000_000), int64(0), int64(1_000_000)
	r := store.UsageRecord{AccountID: 42, Model: "cache-pin-race", StartedAt: started, CompletedAt: started + 1,
		StatusCode: 200, UpstreamSendState: "sent", InputTokens: &input, CachedTokens: &zero, CacheWriteTokens: &zero, OutputTokens: &zero, CostMicros: &recorded}
	id, err := s.StartUsageRecord(t.Context(), &r)
	if err != nil {
		t.Fatal(err)
	}
	r.Outcome = "succeeded"
	if err := s.FinishUsageRecord(t.Context(), id, &r); err != nil {
		t.Fatal(err)
	}
}
