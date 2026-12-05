package offer

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/leftathome/nagus/internal/textclean"
)

// MatchKeys are what a held listing keeps so that it can be matched to a
// product AFTER its offer, and so its title, is purged (nagus-z6y): the
// part-number-shaped codes and the capacity its text stated. They are
// potential keys, not a match: nothing counts as matched until quark resolves
// one of them to a product (and a listing whose codes lead to two products
// stays unmatched, as quark's own text rule says).
//
// Codes are UNTRUSTED source text, reduced to tokens. Vetted reports that they
// come from a hint glovebox passed; unvetted codes come from the stored title
// and must go through glovebox before quark or an agent sees them.
type MatchKeys struct {
	Codes      []string // at most MaxMatchCodes, in order of appearance
	CapacityTB string   // "" = none, or more than one distinct capacity
	Vetted     bool
}

// MaxMatchCodes bounds the codes one listing keeps.
const MaxMatchCodes = 8

// Empty reports whether there is nothing to match on.
func (k MatchKeys) Empty() bool { return len(k.Codes) == 0 && k.CapacityTB == "" }

// Replaces reports whether k should replace keys already held: a listing
// that says nothing never erases what it said before, and an unvetted reading
// never replaces a vetted one.
func (k MatchKeys) Replaces(old MatchKeys) bool {
	return !k.Empty() && (k.Vetted || !old.Vetted)
}

// KeysFor returns the keys of an offer: from its hint when glovebox vetted it
// and the hint yields at least one CODE, else from its title, unvetted (a
// vetted capacity alone must not replace the title's codes). A declared part
// number and GTIN are held whole, as quark keys them (product.Hint.Refs);
// the hint's text is tokenized like a title. Its model is not: quark keys a
// model only together with a brand, never as a part number.
func KeysFor(title string, h ProductHint) MatchKeys {
	if h.Vetted {
		k := KeysFromText(h.Text, true)
		var declared []string
		if mpn, ok := declaredMPN(h.MPN); ok {
			declared = append(declared, mpn)
		}
		if g := strings.TrimSpace(h.GTIN); digitsOnly(g) && validGTINShape(g) {
			declared = append(declared, strings.Repeat("0", 14-len(g))+g)
		}
		k.Codes = mergeCodes(declared, k.Codes)
		if len(k.Codes) > 0 {
			return k
		}
	}
	return KeysFromText(title, false)
}

// declaredMPN is a declared part number as quark keys it (trimmed,
// upper-cased), held only when it is part-number-shaped: a letter AND a
// digit, from A-Z 0-9 . _ / -. That refuses placeholders ("N/A", "Unknown")
// that would otherwise hide the title's real codes, and anything that could
// carry a link or an address (":", "@", spaces, "." with "/"). quark would key some of the
// refused ones; those listings fall back to their title's codes.
func declaredMPN(mpn string) (string, bool) {
	k := strings.ToUpper(strings.TrimSpace(mpn))
	// "." with "/" is how a scheme-less link looks ("bit.ly/3xYz9"); no
	// part number nagus has seen needs both.
	if len(k) > 64 || !partShaped(k) || (strings.Contains(k, ".") && strings.Contains(k, "/")) {
		return "", false
	}
	for _, r := range k {
		if (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '.' && r != '_' && r != '/' && r != '-' {
			return "", false
		}
	}
	return k, true
}

// partShaped reports a letter and a digit both present (quark's
// partNumberShaped).
func partShaped(s string) bool {
	return strings.ContainsAny(s, "0123456789") && strings.ContainsAny(s, "ABCDEFGHIJKLMNOPQRSTUVWXYZ")
}

// mergeCodes puts the declared codes first, then the read ones, once each,
// at most MaxMatchCodes.
func mergeCodes(declared, read []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, c := range append(declared, read...) {
		if !seen[c] && len(out) < MaxMatchCodes {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

func validGTINShape(g string) bool {
	switch len(g) {
	case 8, 12, 13, 14:
		return validGTIN(g)
	}
	return false
}

// KeysFromText reads codes and capacity from untrusted text. Tokenizing
// mirrors quark's free-text rule (QUARK-02, product.TextRefs) so a held code is
// exactly the key quark would look up: upper-cased runs of letters, digits,
// '-' and '.', edge punctuation trimmed, 5 to 64 long, holding a letter and a
// digit; or a GTIN-shaped digit run with a valid check digit. Measurements
// ("7200RPM", "3.5IN") are dropped so they do not use up the slots.
//
// Known differences from quark's keys: invisible runes are stripped first
// (quark splits on a joiner), so a title hiding a joiner inside a part number
// yields one code here and two tokens there. nagus strips the same runes from
// the hint text it sends quark, so for vetted text the keys agree.
func KeysFromText(text string, vetted bool) MatchKeys {
	text = textclean.StripInvisible(text)
	k := MatchKeys{Vetted: vetted, CapacityTB: capacityTB(text)}
	seen := map[string]bool{}
	fields := strings.FieldsFunc(strings.ToUpper(text), func(r rune) bool {
		return r != '-' && r != '.' && (r < 'A' || r > 'Z') && (r < '0' || r > '9')
	})
	for _, f := range fields {
		if len(k.Codes) == MaxMatchCodes {
			break
		}
		f = strings.Trim(f, ".-")
		if len(f) < 5 || len(f) > 64 || measurement.MatchString(f) {
			continue
		}
		if code, ok := codeOf(f); ok && !seen[code] {
			seen[code] = true
			k.Codes = append(k.Codes, code)
		}
	}
	if len(k.Codes) == 0 {
		k.Codes = nil
	}
	return k
}

// codeOf returns the key a token is held as: a valid GTIN left-padded to 14
// digits (quark's NormalizeGTIN), or a part-number-shaped token (a letter AND
// a digit, quark's partNumberShaped) as is. "2024-11-30" is neither.
func codeOf(tok string) (string, bool) {
	if digitsOnly(tok) {
		if validGTINShape(tok) {
			return strings.Repeat("0", 14-len(tok)) + tok, true
		}
		return "", false
	}
	return tok, partShaped(tok)
}

func digitsOnly(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// validGTIN checks the GS1 check digit of an all-digit string.
func validGTIN(g string) bool {
	sum, weight := 0, 3
	for i := len(g) - 2; i >= 0; i-- {
		sum += int(g[i]-'0') * weight
		weight = 4 - weight
	}
	return int(g[len(g)-1]-'0') == (10-sum%10)%10
}

// measurement matches tokens that are a quantity and a unit, not a part.
var measurement = regexp.MustCompile(`^\d+(\.\d+)?-?(TB|GB|MB|KB|RPM|IN|INCH|MM|CM|GBPS|MBPS|HRS?|PCS|PACK|LOT|X)$`)

// capacityRe is the hdd extractor's capacity pattern (internal/extract/hdd):
// TB or GB in one case, so a "6Gb/s" link speed is not read as a capacity.
var capacityRe = regexp.MustCompile(`(\d+(?:\.\d+)?)\s*(TB|tb|GB|gb)\b`)

// capacityTB returns the one capacity text states, in TB ("16", "0.5"), or ""
// when it states none or several ("lot of 4TB and 8TB" is not one product).
// GB values under 100 are skipped: they are caches and RAM, not drives.
func capacityTB(text string) string {
	found := ""
	for _, m := range capacityRe.FindAllStringSubmatch(text, -1) {
		v, err := strconv.ParseFloat(m[1], 64)
		if err != nil || v <= 0 {
			continue
		}
		if strings.EqualFold(m[2], "GB") {
			if v < 100 {
				continue
			}
			v /= 1000
		}
		tb := strconv.FormatFloat(v, 'f', -1, 64)
		if found != "" && found != tb {
			return ""
		}
		found = tb
	}
	return found
}
