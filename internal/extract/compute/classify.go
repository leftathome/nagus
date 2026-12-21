package compute

import (
	"regexp"
	"strings"

	"github.com/leftathome/nagus/internal/listing"
)

// Out-of-scope reasons (design section 1). Each is carried by an OutOfScope
// error so the ingest log can count skips by reason.
const (
	ReasonLaptop           = "laptop"
	ReasonAllInOne         = "all_in_one"
	ReasonFullTower        = "full_tower"
	ReasonComponent        = "component"
	ReasonAccessory        = "accessory"
	ReasonLot              = "lot"
	ReasonNetwork          = "network"
	ReasonStorageAppliance = "storage_appliance"
	ReasonUnclassified     = "unclassified"
	ReasonNoPrice          = "no_price"
)

// OutOfScope is returned by Extract for a listing that is not a compute item.
// It satisfies errors.Is(err, listing.ErrNotInCategory), so the ingester
// records the skip and removes any item stored before the rule existed.
type OutOfScope struct{ Reason string }

func (e *OutOfScope) Error() string { return "compute: not in category: " + e.Reason }
func (e *OutOfScope) Unwrap() error { return listing.ErrNotInCategory }

// SkipReason names why a listing was skipped, for per-reason ingest counts.
func (e *OutOfScope) SkipReason() string { return e.Reason }

// ErrNoPrice rejects a listing that states no price. It matches
// listing.ErrNotInCategory ON PURPOSE, though the listing is a compute item:
// the ingester then deletes the copy stored under its id, so a listing that
// lost its price does not keep surfacing at the old one (a Shopify source has
// no freshness purge).
var ErrNoPrice error = noPriceError{}

type noPriceError struct{}

func (noPriceError) Error() string      { return "compute: no price" }
func (noPriceError) SkipReason() string { return ReasonNoPrice }
func (noPriceError) Unwrap() error      { return listing.ErrNotInCategory }

var (
	lotRe = regexp.MustCompile(`(?i)\blots?\b|\b(?:set|pack|bundle)\s+of\s+\d+|\b\d+\s*(?:pcs|pieces|units)\b|\bqty\.?\s*[2-9]\b`)

	laptopRe = regexp.MustCompile(`(?i)\b(laptop|notebook|chromebook|macbook|thinkpad|latitude|elitebook|probook|zenbook|ultrabook|ipad|tablet)\b`)
	aioRe    = regexp.MustCompile(`(?i)\ball[- ]in[- ]one\b|\baio\b|\bimac\b`)
	towerRe  = regexp.MustCompile(`(?i)\b(full|mid|mini|micro)[- ]tower\b|\btower\b|\bgaming (?:pc|desktop)\b|\bmac\s?pro\b`)

	// strongAccRe words name the thing sold when they lead the title; weakAccRe
	// words only mean an accessory with "for <model>" after them.
	strongAccRe = regexp.MustCompile(`(?i)\b(case|enclosure|stand|dock|docking station|cable|adapter|charger|power supply|power supplies|psu|cooler|heatsink|mount|bracket|keyboard|mouse|monitor|sleeve|cover|battery|screwdriver|thermal paste)\b`)
	weakAccRe   = regexp.MustCompile(`(?i)\b(rails?|rail kit|bezel|caddy|caddies|fan|hub|hat|shield)\b`)
	forRe       = regexp.MustCompile(`(?i)\bfor\b`)

	// Part nouns that reject a listing even when it names a known model
	// ("M920q Motherboard", "Pi 5 Active Cooler"): per-model searches return
	// exactly these. A "with/incl/+" before the noun makes it a bundle.
	boardRe   = regexp.MustCompile(`(?i)\b(motherboard|mainboard|system board|logic board)\b`)
	coolingRe = regexp.MustCompile(`(?i)\b(heat ?sink|cooler|cooling fan|cpu fan|rail kits?)\b`)

	componentRe  = regexp.MustCompile(`(?i)\b(motherboard|mainboard|system board|logic board|cpu|processor|dimm|memory|ram|ssd|hdd|hard drive|hard disk|gpu|graphics card|raid controller|hba|nic|drive)\b`)
	networkRe    = regexp.MustCompile(`(?i)\b(switch|firewall|router|access point|fortigate|unifi|meraki|ubiquiti|netgear|palo alto|sonicwall|pfsense appliance)\b`)
	storageAppRe = regexp.MustCompile(`(?i)\b(nas|disk shelf|jbod|das|san|storage array|synology|qnap|netapp)\b`)

	nasRe         = regexp.MustCompile(`(?i)\bnas\b`)
	sffWordsRe    = regexp.MustCompile(`(?i)\b(mini pc|micro pc|mini desktop|nuc|usff|small form factor|sff|tiny|ultra small form factor)\b`)
	serverWordsRe = regexp.MustCompile(`(?i)\b(server|poweredge|proliant|rackmount|rack mount|[124]u)\b`)
	supermicroRe  = regexp.MustCompile(`(?i)\bsupermicro\b`)
	sbcWordsRe    = regexp.MustCompile(`(?i)\b(raspberry\s?pi|orange\s?pi|rock\s?pi|banana\s?pi|single[- ]board|sbc|compute module)\b`)

	bundleMarkRe = regexp.MustCompile(`(?i)\b(with|w/|incl\.?|including|kit)\b|\+|&`)
	sbcBundleRe  = regexp.MustCompile(`(?i)\b(kit|bundle|starter|combo)\b|(?:\bwith\b|\bw/|\+|\bincl\w*)\s*(?:official\s*)?(?:case|psu|power|adapter|sd|microsd|card|fan|cooler|heatsink|hat|cable|ssd)`)
)

// isAccessory reports a listing that sells an accessory rather than a system.
// A strong accessory word counts when it leads the title or "for" follows it
// and no "with/incl/+" precedes it (so "Pi 5 with case" is a kit, not a case).
// A weak word counts only when "for" follows it.
func isAccessory(text string) bool {
	if loc := strongAccRe.FindStringIndex(text); loc != nil {
		before, after := text[:loc[0]], text[loc[1]:]
		if !bundleMarkRe.MatchString(before) && (len(strings.Fields(before)) <= 3 || forRe.MatchString(after)) {
			return true
		}
	}
	if loc := weakAccRe.FindStringIndex(text); loc != nil && forRe.MatchString(text[loc[1]:]) {
		return true
	}
	return false
}

// partReason names the part a listing sells when a part noun is not part of a
// bundle ("with ..."), "" otherwise.
func partReason(text string) string {
	for _, p := range []struct {
		re     *regexp.Regexp
		reason string
	}{{boardRe, ReasonComponent}, {coolingRe, ReasonAccessory}} {
		if loc := p.re.FindStringIndex(text); loc != nil && !bundleMarkRe.MatchString(text[:loc[0]]) {
			return p.reason
		}
	}
	return ""
}

// classify places a listing in one of the four classes or names why it is out
// of scope. model is the model-table row, when one matched.
func classify(text string) (class string, me modelEntry, model string, reason string) {
	switch {
	case lotRe.MatchString(text):
		return "", me, "", ReasonLot
	case laptopRe.MatchString(text):
		return "", me, "", ReasonLaptop
	case aioRe.MatchString(text):
		return "", me, "", ReasonAllInOne
	case isAccessory(text):
		return "", me, "", ReasonAccessory
	}
	if r := partReason(text); r != "" {
		return "", me, "", r
	}
	// A NAS sold as a "Mini PC" (Beelink ME, GMKtec G9) is a storage appliance
	// (design section 1); check it before a model row or the mini-PC words claim it.
	if nasRe.MatchString(text) {
		return "", me, "", ReasonStorageAppliance
	}
	if e, name, ok := findModel(text); ok {
		return e.class, e, name, ""
	}
	switch {
	case sbcWordsRe.MatchString(text):
		return ClassSBC, me, "", ""
	case sffWordsRe.MatchString(text):
		return ClassSFF, me, "", ""
	case serverWordsRe.MatchString(text):
		return ClassServer, me, "", ""
	case towerRe.MatchString(text):
		return "", me, "", ReasonFullTower
	case storageAppRe.MatchString(text):
		return "", me, "", ReasonStorageAppliance
	case networkRe.MatchString(text):
		return "", me, "", ReasonNetwork
	case componentRe.MatchString(text):
		return "", me, "", ReasonComponent
	case supermicroRe.MatchString(text):
		return ClassServer, me, "", ""
	}
	return "", me, "", ReasonUnclassified
}
