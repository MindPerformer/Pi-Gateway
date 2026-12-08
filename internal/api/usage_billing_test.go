package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"pi-gateway/internal/pricing"
	"pi-gateway/internal/store"
	"pi-gateway/internal/upstream"
)

func TestUsageBillsActualServiceTier(t *testing.T) {
	for _, tc := range []struct {
		name, requested, returned, wantTier string
		wantInput                           float64
	}{
		{"downgraded", "priority", "default", "standard", 2},
		{"confirmed fast", "priority", "priority", "fast", 4},
		{"upstream upgrade", "default", "fast", "fast", 4},
		{"missing confirmation", "priority", "", "fast", 4},
		{"auto confirmation", "priority", "auto", "fast", 4},
		{"flex", "auto", "flex", "flex", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracker := &usageTracker{model: "gpt-6-sol", tier: tc.requested, usage: upstream.Usage{HasUsage: true, InputTokens: 1000, OutputTokens: 100}}
			if tc.returned != "" {
				tracker.noteResponseMetadata("response.completed", map[string]any{"response": map[string]any{"service_tier": tc.returned}})
			}
			d := tracker.billingDetails()
			reportTestFailure(t, d.Tier != tc.wantTier || d.EffectiveRates.Input != tc.wantInput || d.TotalCostMicros == nil, func() {
				t.Fatalf("actual tier pricing: %+v", d)
			})
			cost, _ := tracker.cost()
			reportTestFailure(t, cost == nil || *cost != *d.TotalCostMicros, func() {
				t.Fatal("cost differs from detail")
			})
		})
	}
}

func TestUsageBillsWireTierAtOriginalRequestTime(t *testing.T) {
	before := time.Date(2027, 3, 1, 7, 59, 59, 999000000, time.UTC)
	after := before.Add(time.Millisecond)
	for _, tc := range []struct {
		name, requested, body, host, returned, tier string
		at                                          time.Time
		want                                        int64
	}{
		{"removed tier", "priority", `{}`, "chatgpt.com", "", "standard", before, 2000},
		{"wire override", "default", `{"service_tier":"priority"}`, "api.openai.com", "", "fast", before, 4000},
		{"ChatGPT generic confirmation", "priority", `{"service_tier":"ultrafast"}`, "chatgpt.com", "default", "ultrafast", before, 6000},
		{"API confirmed downgrade", "priority", `{"service_tier":"ultrafast"}`, "api.openai.com", "default", "standard", before, 2000},
		{"different backend", "priority", `{"service_tier":"ultrafast"}`, "chatgpt.com.example", "default", "standard", before, 2000},
		{"promotion ended", "priority", `{"service_tier":"ultrafast"}`, "chatgpt.com", "auto", "ultrafast", after, 12000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracker := &usageTracker{model: "gpt-6.2-sol", tier: tc.requested, startedMS: tc.at.UnixMilli(), usage: upstream.Usage{HasUsage: true, InputTokens: 1000}}
			sink := &usageSink{Sink: upstream.NopSink{}, t: tracker}
			sink.OnRequestHeaders("https://"+tc.host+"/v1/responses", nil)
			// Transport compression does not change the original JSON passed to
			// the sink, so the tier is still available for settlement.
			sink.OnRequestBody([]byte(tc.body), true)
			sink.OnFrame("in", "sse_event", "response.completed", nil, map[string]any{"response": map[string]any{"service_tier": tc.returned}})
			d := tracker.billingDetails()
			if d.Tier != tc.tier || d.TotalCostMicros == nil || *d.TotalCostMicros != tc.want || d.PricedAt != tc.at.UnixMilli() || d.UpstreamHost != tc.host || d.SentTier == nil || d.ServedTier == nil {
				t.Fatalf("wire/date settlement: %+v, want %s/%d", d, tc.tier, tc.want)
			}
			raw, err := json.Marshal(d)
			if err != nil {
				t.Fatal(err)
			}
			if tier, _ := pricing.BilledTierFromDetails(tc.requested, tc.returned, string(raw)); tier != tc.tier {
				t.Fatalf("historical repricing lost wire precedence: %s, want %s", tier, tc.tier)
			}
		})
	}
}

func TestUsageMetadataAndBillingSnapshotPersistence(t *testing.T) {
	db, err := store.Open(":memory:")
	reportTestFailure(t, err != nil, func() {
		t.Fatal(err)
	})
	defer db.Close()
	tracker := &usageTracker{store: db, model: "alias", requestID: "billing", startedMS: time.Now().UnixMilli(), usage: upstream.Usage{HasUsage: true, InputTokens: 300000, CachedTokens: 200000, OutputTokens: 1000}}
	tracker.noteRequestMetadata([]byte(`{"model":"alias","reasoning":{"effort":"xhigh"},"service_tier":"priority"}`))
	id, err := db.StartUsageRecord(t.Context(), &store.UsageRecord{RequestID: "billing", Model: "alias", ReasoningEffort: tracker.reasoningEffort, RequestedServiceTier: tracker.tier})
	reportTestFailure(t, err != nil, func() {
		t.Fatal(err)
	})
	tracker.rowID = id
	sink := &usageSink{Sink: upstream.NopSink{}, t: tracker}
	sink.OnRequestHeaders("https://api.openai.com/v1/responses", nil)
	sink.OnRequestBody([]byte(`{"model":"alias","service_tier":"priority"}`), false)
	sink.OnFrame("in", "sse_event", "response.created", nil, map[string]any{"response": map[string]any{"service_tier": "priority", "model": "gpt-5.5"}})
	sink.OnFrame("in", "sse_event", "response.completed", nil, map[string]any{"response": map[string]any{"service_tier": "default", "model": "gpt-6-sol"}})
	tracker.finalize(context.Background(), store.OutcomeOK, "")
	rows, _, err := db.ListUsageRecords(t.Context(), store.UsageFilter{})
	reportTestFailure(t, err != nil || len(rows) != 1, func() {
		t.Fatalf("records %v %v", rows, err)
	})
	row := rows[0]
	reportTestFailure(t, row.ReasoningEffort != "xhigh" || row.RequestedServiceTier != "priority" || row.ServiceTier != "default" || row.Model != "gpt-6-sol" || row.PriceVersion != pricing.Version, func() {
		t.Fatalf("metadata %+v", row)
	})
	var d pricing.Breakdown
	{
		err := json.Unmarshal([]byte(row.BillingDetails), &d)
		reportTestFailure(t, err != nil, func() {
			t.Fatal(err)
		})
	}
	reportTestFailure(t, !d.LongContext || d.Tier != "standard" || d.TotalCostMicros == nil || row.CostMicros == nil || *d.TotalCostMicros != *row.CostMicros, func() {
		t.Fatalf("stored bill %+v", d)
	})
	reportTestFailure(t, d.ContextMultipliers.Input != 2 || d.ContextMultipliers.Output != 1.5 || d.TierMultipliers.Input != 1, func() {
		t.Fatal("incorrect stored rates")
	})
	if d.SentTier == nil || *d.SentTier != "priority" || d.ServedTier == nil || *d.ServedTier != "default" || d.UpstreamHost != "api.openai.com" || d.PricedAt != tracker.startedMS {
		t.Fatalf("billing metadata was not persisted: %+v", d)
	}
}

func TestUsageNoTokensRemainsUnpriced(t *testing.T) {
	tracker := &usageTracker{model: "gpt-6-sol", actualTier: "priority"}
	d := tracker.billingDetails()
	reportTestFailure(t, d.TotalCostMicros != nil || d.BaseCostMicros != nil || d.UnavailableReason != "missing_usage", func() {
		t.Fatalf("missing usage became zero: %+v", d)
	})
	tracker.noteRequestMetadata([]byte(`{"reasoning":{"effort":"low"}}`))
	reportTestFailure(t, tracker.reasoningEffort != "low" || tracker.tier != "", func() {
		t.Fatal("wrong request metadata")
	})
	tracker.noteRequestMetadata([]byte(`{"input":[]}`))
	reportTestFailure(t, tracker.reasoningEffort != "", func() {
		t.Fatal("removed reasoning was restored")
	})
}

func TestUsageCancellationSettlesOnlyReportedTokens(t *testing.T) {
	for _, tc := range []struct{ name, event string }{
		{"before_usage", ""},
		{"after_partial_usage", "response.incomplete"},
		{"after_early_usage", "response.in_progress"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hasUsage := tc.event != ""
			db, err := store.Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			tracker := &usageTracker{store: db, logger: slog.Default(), model: "gpt-6.1-sol", keyID: 7, requestID: tc.name, startedMS: time.Now().UnixMilli()}
			tracker.rowID, err = db.StartUsageRecord(t.Context(), &store.UsageRecord{RequestID: tc.name, APIKeyID: 7, Model: tracker.model, Outcome: "running", StartedAt: tracker.startedMS})
			if err != nil {
				t.Fatal(err)
			}
			sink := &usageSink{Sink: upstream.NopSink{}, t: tracker}
			if hasUsage {
				frame := map[string]any{"response": map[string]any{"usage": map[string]any{"input_tokens": 1000, "output_tokens": 100, "total_tokens": 1100}}}
				sink.OnFrame("in", "sse_event", tc.event, nil, frame)
				if upstream.IsTerminal(tc.event) {
					sink.OnUsage(upstream.ExtractUsage(frame))
				}
			}
			// Missing usage on a later frame must not erase a count already
			// received, including an incomplete response's actual token usage.
			sink.OnFrame("in", "sse_event", "response.output_text.delta", nil, map[string]any{"delta": "text"})
			sink.OnUsage(upstream.Usage{})
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			tracker.finalize(ctx, store.OutcomeAborted, context.Canceled.Error())
			rows, _, err := db.ListUsageRecords(t.Context(), store.UsageFilter{})
			if err != nil || len(rows) != 1 {
				t.Fatalf("cancelled record: %v, %v", rows, err)
			}
			row := rows[0]
			if row.Outcome != "cancelled" {
				t.Fatalf("cancelled row was not retained: %+v", row)
			}
			wantCost, wantCharges := int64(0), 0
			if hasUsage {
				wantCost, wantCharges = 3000, 1
				if row.CostMicros == nil || *row.CostMicros != wantCost || row.InputTokens == nil || *row.InputTokens != 1000 || row.OutputTokens == nil || *row.OutputTokens != 100 {
					t.Fatalf("reported usage was lost on cancellation: %+v", row)
				}
			} else if row.CostMicros != nil || row.InputTokens != nil || row.OutputTokens != nil || row.CostSource != "unknown" {
				t.Fatalf("missing usage was treated as a known zero: %+v", row)
			}
			var charges int
			if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM key_charge_events WHERE request_id=?`, tc.name).Scan(&charges); err != nil || charges != wantCharges {
				t.Fatalf("settlement entries = %d, want %d: %v", charges, wantCharges, err)
			}
			windows, err := db.KeyBudgetStatus(t.Context(), 7, tracker.completedMS)
			if err != nil || len(windows) != 2 {
				t.Fatalf("budget windows: %+v, %v", windows, err)
			}
			for _, window := range windows {
				if window.UsedMicros != wantCost {
					t.Fatalf("cancelled request budget = %+v, want %d", window, wantCost)
				}
			}
		})
	}
}
