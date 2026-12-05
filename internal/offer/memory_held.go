package offer

import (
	"context"
	"sort"
	"time"
)

var _ HeldStore = (*MemoryStore)(nil)

// hold is the memory adapter's half of Held. Caller holds m.mu.
func (m *MemoryStore) hold(sourceID string, r Retention, now time.Time) {
	if m.held == nil {
		m.held = map[[2]string]Held{}
	}
	ended := r.HeldEndCutoff(now)
	for id, o := range m.offers {
		if sourceID != "" && o.SourceID != sourceID {
			continue
		}
		key := [2]string{o.SourceID, o.SourceKey}
		h, ok := m.held[key]
		if !ok {
			h = Held{SourceID: o.SourceID, SourceKey: o.SourceKey, Condition: o.Condition, FirstSeen: o.FirstSeen}
		}
		if h.StartPriceCents == 0 {
			h.StartPriceCents, h.Currency = o.PriceCents, o.Currency
			if hist := m.history[id]; len(hist) > 0 {
				h.StartPriceCents, h.Currency = hist[0].PriceCents, hist[0].Currency
			}
		}
		if !ok || o.LastSeen.After(h.LastSeen) {
			h.HeldAt, h.LastSeen = now, o.LastSeen
		}
		if !o.EndsAt.IsZero() {
			h.EndsAt = o.EndsAt
		}
		if o.Resolution.ProductID != "" {
			h.ProductID = o.Resolution.ProductID
		}
		if k := KeysFor(o.Title, o.ProductHint); k.Replaces(h.Keys) {
			h.Keys = k
		}
		m.held[key] = h
	}
	for k, h := range m.held {
		if sourceID != "" && h.SourceID != sourceID {
			continue
		}
		if h.HeldAt.Before(now.Add(-r.HoldFor)) || (!h.EndsAt.IsZero() && h.EndsAt.Before(ended)) {
			delete(m.held, k)
		}
	}
}

// HeldListings implements HeldStore.
func (m *MemoryStore) HeldListings(ctx context.Context, sourceID string) ([]Held, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []Held
	for _, h := range m.held {
		if sourceID == "" || h.SourceID == sourceID {
			out = append(out, h)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SourceID != out[j].SourceID {
			return out[i].SourceID < out[j].SourceID
		}
		return out[i].SourceKey < out[j].SourceKey
	})
	return out, nil
}
