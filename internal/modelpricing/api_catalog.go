package modelpricing

import (
	"context"
	"sort"
	"strconv"

	"pi-gateway/internal/pricing"
)

// APISnapshot supplies maker list prices for quota valuation. Subscription
// discounts and manual billing overrides do not change the value of a plan's
// quota in Magpie, even though they may change the usage statistics view.
func (s *Service) APISnapshot() *pricing.Snapshot { return s.apiSnapshot.Load() }

func retainMakerQuote(d *state, source Source, price pricing.ModelPrice, quotedAt int64) {
	m := modelRecord(d, price.Model)
	current, exists := m.MakerQuotes[source.ID]
	hash := sourceHash(source)
	if exists && current.SourceHash == hash && current.QuotedAt > quotedAt {
		return
	}
	price = clonePrice(price)
	price.Source, price.SourceID, price.SourceURL = "external", source.ID, source.URL
	m.MakerQuotes[source.ID] = makerQuote{Price: price, SourceHash: hash, QuotedAt: quotedAt}
}

// Older state kept maker quotes only in approved prices or bounded review runs.
// Move those quotes into their own durable map before runs can be pruned. A
// non-nil (even empty) map marks an already migrated model, so deleting a source
// cannot later resurrect its old runs when the source ID is reused.
func migrateMakerQuotes(d *state) {
	legacy := map[string]bool{}
	for id, model := range d.Models {
		if model.MakerQuotes != nil {
			continue
		}
		legacy[id] = true
		model.MakerQuotes = map[string]makerQuote{}
		for sourceID, price := range model.External {
			source, exists := d.Sources[sourceID]
			if !exists || source.Format != "models_dev" || price.SourceURL != "" && price.SourceURL != source.URL {
				continue
			}
			retainMakerQuote(d, source, price, source.LastSuccessAt)
		}
	}
	runs := append([]SyncRun(nil), d.Runs...)
	sort.SliceStable(runs, func(i, j int) bool { return runs[i].CreatedAt < runs[j].CreatedAt })
	for _, run := range runs {
		source, exists := d.Sources[run.SourceID]
		if !exists || source.Format != "models_dev" || run.Status == "failed" || run.SourceHash != sourceHash(source) {
			continue
		}
		for _, item := range run.Items {
			if d.Models[item.Model] == nil {
				legacy[item.Model] = true
			}
			if legacy[item.Model] {
				retainMakerQuote(d, source, item.After, run.CreatedAt)
			}
		}
	}
}

func buildAPISnapshot(d *state) (*pricing.Snapshot, error) {
	api := &state{Revision: d.Revision, Models: map[string]*modelState{}}
	for id, m := range d.Models {
		var selected string
		var latest int64
		for sourceID, quote := range m.MakerQuotes {
			source, ok := d.Sources[sourceID]
			if !ok || source.Format != "models_dev" || !source.Enabled || quote.SourceHash != sourceHash(source) {
				continue
			}
			if selected == "" || quote.QuotedAt > latest || quote.QuotedAt == latest && sourceID < selected {
				selected, latest = sourceID, quote.QuotedAt
			}
		}
		if selected != "" {
			api.Models[id] = &modelState{Model: id, Following: selected, External: map[string]pricing.ModelPrice{selected: m.MakerQuotes[selected].Price}}
		}
	}
	snapshot, err := buildSnapshot(api)
	if err != nil {
		return nil, err
	}
	return pricing.NewSnapshot(strconv.FormatInt(d.Revision, 10)+":api", snapshot.Models())
}

const makerSourceID = "models-dev"

// Bootstrap the same live maker catalog used by Magpie. Once it exists, its
// user's enabled/schedule settings are respected, including disabled sync.
func (s *Service) ensureMakerSource(ctx context.Context) error {
	s.mu.Lock()
	_, exists := s.state.Sources[makerSourceID]
	expected := s.state.Revision
	s.mu.Unlock()
	if exists {
		return nil
	}
	_, err := s.mutate(ctx, expected, "source.bootstrap", func(d *state) error {
		d.Sources[makerSourceID] = Source{ID: makerSourceID, Name: "models.dev", URL: "https://models.dev/api.json", Format: "models_dev", Enabled: true, IntervalHours: 24, AutoApply: true}
		return nil
	})
	return err
}
