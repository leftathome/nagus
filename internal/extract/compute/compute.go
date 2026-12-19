// Package compute implements the "compute" category listing.Extractor
// (servers, small form factor PCs, single board computers, Mac mini / Mac
// Studio): it lifts a glovebox-sanitized listing.Sanitized into an item.Item
// using only deterministic regex and compiled tables (no LLM).
//
// Containment is the same as internal/extract/hdd: the title, variant and
// aspects are read by pattern matching only. Every string attribute is a
// member of a closed enum, a canonical name from the tables in tables.go, or a
// canonical string built from digits captured under a closed pattern, so no
// listing text is ever copied into an attribute. The worst a hostile listing
// can do is produce a wrong or absent value.
//
// Unknown and none are different values. An unknown attribute is ABSENT; "none"
// is a present 0, and only when the listing says so (barebone, no RAM) or the
// class rule does (a bare Raspberry Pi has no storage).
package compute

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/leftathome/nagus/internal/item"
	"github.com/leftathome/nagus/internal/listing"
	"github.com/leftathome/nagus/internal/offer"
)

// Category is the item category this extractor produces.
const Category = "compute"

// Conditions is compute's condition vocabulary. It differs from hdd's: an
// open-box listing is its own value, not "new".
var Conditions = []string{"new", "open-box", "refurb", "used", "parts"}

// Extractor implements listing.Extractor for category "compute".
type Extractor struct {
	defaultCondition string
}

var _ listing.Extractor = (*Extractor)(nil)

// New returns an Extractor with no default condition: a listing that states
// none has an empty condition.
func New() *Extractor { return &Extractor{} }

// NewWithDefaultCondition returns an Extractor that gives a listing stating no
// condition the source's declared one (a manufacturer's own store sells new).
// An empty value means no default; anything outside Conditions is an error.
func NewWithDefaultCondition(c string) (*Extractor, error) {
	if c != "" && !validCondition(c) {
		return nil, fmt.Errorf("compute: defaultCondition %q is not one of %s", c, strings.Join(Conditions, ", "))
	}
	return &Extractor{defaultCondition: c}, nil
}

func validCondition(c string) bool {
	for _, v := range Conditions {
		if v == c {
			return true
		}
	}
	return false
}

// Category returns "compute".
func (e *Extractor) Category() string { return Category }

// Extract normalizes one sanitized listing. It returns an *OutOfScope error
// (matching listing.ErrNotInCategory) for a listing that is not a complete
// compute system, and ErrNoPrice for an unpriced one. A missing spec is not an
// error: the attribute is left absent.
func (e *Extractor) Extract(_ context.Context, s listing.Sanitized) (item.Item, error) {
	// A Shopify variant title ("16GB / 512GB") usually holds the specs, so it
	// is read before the title.
	text := strings.TrimSpace(s.Aspects["variant"] + " " + s.Title)

	cls, me, model, reason := classify(text)
	if reason != "" {
		return item.Item{}, &OutOfScope{Reason: reason}
	}
	if s.PriceCents <= 0 {
		return item.Item{}, ErrNoPrice
	}

	it := item.Item{
		ID:         offer.DeterministicID(s.SourceID, s.SourceKey),
		Category:   Category,
		Class:      item.ClassDurable,
		Title:      s.Title, // untrusted-as-data: carried verbatim, never interpreted
		PriceCents: s.PriceCents,
		Currency:   s.Currency,
		Condition:  e.condition(s.ConditionRaw, text),
		SourceID:   s.SourceID,
		SourceKey:  s.SourceKey,
		SourceURL:  s.SourceURL,
		SeenAt:     s.SeenAt,
		Attributes: map[string]string{"compute_class": cls},
		Tokens:     tokenize(text),
	}
	at := it.Attributes
	if model != "" {
		at["model"] = model
	}

	chip, gen := findChip(cls, text)
	if cls == ClassSBC {
		chip, gen = me.chip, me.gen // implied by the model
	}
	if chip != "" {
		at["chip"] = chip
	}
	if gen != "" {
		at["chip_gen"] = gen
	}

	bundle := cls == ClassSBC && sbcBundleRe.MatchString(text)
	if bundle {
		at["bundle"] = "true"
	}
	sp := parseSpecs(cls, text, bundle)
	if sp.hasRAM {
		at["ram_gb"] = strconv.Itoa(sp.ramGB)
	}
	if sp.hasStorage {
		at["storage_gb"] = strconv.Itoa(sp.storageGB)
	}
	// A Mac's storage is always SSD, which the key carries; its kind is omitted.
	if sp.storageKind != "" && cls != ClassMac {
		at["storage_kind"] = sp.storageKind
	}
	if me.nvme >= 0 && cls != ClassMac {
		at["nvme_slots"] = strconv.Itoa(me.nvme)
	}
	switch {
	case cls == ClassServer:
		if n, ok := statedBays(text); ok {
			at["drive_bays"] = strconv.Itoa(n)
		} else if me.bays >= 0 {
			at["drive_bays"] = strconv.Itoa(me.bays)
		}
	case cls == ClassSFF && me.bays >= 0:
		at["drive_bays"] = strconv.Itoa(me.bays)
	}

	if k := modelKey(cls, model, chip, sp); k != "" {
		at["model_key"] = k
	}

	// "fixed" for stores; an eBay listing says how it is bought, and a current
	// bid is not a price.
	at["listing_format"] = "fixed"
	if strings.Contains(strings.ToUpper(s.Aspects["buying_options"]), "AUCTION") {
		at["listing_format"] = "auction"
	}

	// Store sale: the store's own list price, as the wine extractor does.
	if cmp, err := strconv.ParseInt(s.Aspects["compare_at_cents"], 10, 64); err == nil && cmp > s.PriceCents {
		at["list_price_cents"] = strconv.FormatInt(cmp, 10)
		at["discount_pct"] = strconv.FormatInt((cmp-s.PriceCents)*100/cmp, 10)
	}

	if err := it.Validate(); err != nil {
		return item.Item{}, fmt.Errorf("compute: extract: %w", err)
	}
	return it, nil
}

// modelKey is the reference-price grouping key (design section 2). It is empty
// when any component is unknown.
func modelKey(cls, model, chip string, sp specs) string {
	if model == "" {
		return ""
	}
	switch cls {
	case ClassMac:
		if chip == "" || !sp.hasRAM || !sp.hasStorage {
			return ""
		}
		return fmt.Sprintf("%s %s %s %s", model, chip, sizeLabel(sp.ramGB), sizeLabel(sp.storageGB))
	case ClassSBC:
		if !sp.hasRAM {
			return ""
		}
		return fmt.Sprintf("%s %s", model, sizeLabel(sp.ramGB))
	default: // sff, server
		if chip == "" {
			return ""
		}
		return model + " " + chip
	}
}

// sizeLabel renders GB as "512GB" or, from 1000, "1TB" / "1.5TB".
func sizeLabel(gb int) string {
	if gb >= 1000 {
		return strconv.FormatFloat(float64(gb)/1000, 'f', -1, 64) + "TB"
	}
	return strconv.Itoa(gb) + "GB"
}

// conditionByID maps eBay's numeric conditionId, and the normalized words
// themselves, to compute's vocabulary. Unlike hdd, 1500 (new other / open box)
// is "open-box", not "new".
var conditionByID = map[string]string{
	"1000": "new",
	"1500": "open-box",
	"2000": "refurb", "2010": "refurb", "2020": "refurb", "2030": "refurb", "2500": "refurb",
	"3000": "used",
	"7000": "parts",
	"new":  "new", "open-box": "open-box", "open box": "open-box",
	"refurb": "refurb", "refurbished": "refurb", "used": "used", "parts": "parts",
}

var conditionKeywords = []struct {
	condition string
	re        *regexp.Regexp
}{
	{"parts", regexp.MustCompile(`(?i)\bfor parts\b|\bas[- ]is\b|\bnot working\b|\bbroken\b`)},
	{"open-box", regexp.MustCompile(`(?i)\bopen[- ]box\b`)},
	{"refurb", regexp.MustCompile(`(?i)\b(?:refurbished|refurb|renewed|recertified)\b`)},
	{"used", regexp.MustCompile(`(?i)\b(?:used|pre-?owned)\b`)},
	// A bare "new" is too common in titles ("New Arrival"); only strong phrases.
	{"new", regexp.MustCompile(`(?i)\bbrand new\b|\bfactory sealed\b|\bnew in box\b|\bsealed\b`)},
}

// condition reads the source's own code first, then the title, then the
// source's declared default. It is "" when none of them states one: there is
// no inferred default.
func (e *Extractor) condition(raw, text string) string {
	if c, ok := conditionByID[strings.ToLower(strings.TrimSpace(raw))]; ok {
		return c
	}
	for _, ck := range conditionKeywords {
		if ck.re.MatchString(text) {
			return ck.condition
		}
	}
	return e.defaultCondition
}

var tokenRe = regexp.MustCompile(`[^a-z0-9]+`)

// tokenize lowercases text and splits it on non-alphanumerics for FTS,
// dropping single characters and duplicates.
func tokenize(text string) []string {
	parts := tokenRe.Split(strings.ToLower(text), -1)
	seen := make(map[string]bool, len(parts))
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if len(p) < 2 || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}
