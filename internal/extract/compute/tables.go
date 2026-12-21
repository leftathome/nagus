package compute

import (
	"regexp"
	"strconv"
	"strings"
)

// The model and chip tables are compiled into nagus. A string attribute is
// only ever a member of these tables or built from a captured digit group
// validated against a closed set, so no listing text reaches an attribute.

// Classes.
const (
	ClassServer = "server"
	ClassSFF    = "sff"
	ClassSBC    = "sbc"
	ClassMac    = "mac"
)

// modelEntry is one row of the model table. NVMe and Bays are the chassis
// facts of section 2 of the design; -1 means "not checked", which leaves the
// attribute absent (a model missing here has neither attribute).
type modelEntry struct {
	re    *regexp.Regexp
	class string
	model string // canonical name; when empty, build() derives it from the match
	build func(m []string) string
	need  *regexp.Regexp // when set, the text must also match it (a vendor name alone is not a server)
	chip  string         // chip implied by the model (sbc), else ""
	gen   string         // chip_gen implied by the model (sbc), else ""
	nvme  int
	bays  int
}

func entry(class, model, pattern string) modelEntry {
	return modelEntry{re: regexp.MustCompile(`(?i)` + pattern), class: class, model: model, nvme: -1, bays: -1}
}

func sbc(model, pattern, chip, gen string) modelEntry {
	e := entry(ClassSBC, model, pattern)
	e.chip, e.gen = chip, gen
	return e
}

// models is tried in order; the first match wins, so a longer name precedes
// the shorter one it contains.
//
// nvme/bays are filled ONLY for the entries below that carry them. Every other
// model leaves them absent; rows are added when someone has checked a manual
// (design section 2).
var models = func() []modelEntry {
	var t []modelEntry
	// mac
	t = append(t,
		entry(ClassMac, "Mac mini", `\bmac\s?mini\b`),
		entry(ClassMac, "Mac Studio", `\bmac\s?studio\b`),
	)
	// sbc: the chip is implied by the model.
	t = append(t,
		sbc("Raspberry Pi CM5", `\b(?:raspberry\s?pi\s*)?(?:cm5|compute\s+module\s*5)\b`, "BCM2712", "bcm2712"),
		sbc("Raspberry Pi 5", `\braspberry\s?pi\s*5\b`, "BCM2712", "bcm2712"),
		sbc("Raspberry Pi 4", `\braspberry\s?pi\s*4\b`, "BCM2711", "bcm2711"),
		sbc("Orange Pi 5 Plus", `\borange\s?pi\s*5\s*(?:plus|\+)`, "RK3588", "rk3588"),
		sbc("Orange Pi 5", `\borange\s?pi\s*5\b`, "RK3588S", "rk3588"),
		sbc("Rock 5B", `\brock\s?5b\b`, "RK3588", "rk3588"),
	)
	// The Raspberry Pi 5 has no M.2 slot of its own (PCIe is exposed on an FFC
	// connector for a HAT), so its count is a 0. It is the only row filled.
	for i := range t {
		if t[i].model == "Raspberry Pi 5" {
			t[i].nvme = 0
		}
	}
	// sff: ThinkCentre Tiny (q suffix), EliteDesk/ProDesk Mini, OptiPlex Micro.
	for _, id := range []string{"M710q", "M720q", "M910q", "M920q", "M70q", "M75q", "M90q"} {
		// nvme/bays stay unset: several of these span generations whose slot
		// counts differ, and nobody has checked them (design section 2).
		t = append(t, entry(ClassSFF, id, `\b`+strings.ToLower(id)+`\b`))
	}
	{
		e := entry(ClassSFF, "", `\b(elitedesk|prodesk)\s*(\d{3})\s*g([3-9])\s*(?:mini|dm|desktop mini)\b`)
		e.build = func(m []string) string {
			name := "EliteDesk"
			if strings.EqualFold(m[1], "prodesk") {
				name = "ProDesk"
			}
			return name + " " + m[2] + " G" + m[3] + " Mini"
		}
		t = append(t, e)
	}
	{
		e := entry(ClassSFF, "", `\boptiplex\s*([357]\d{3})\s*(?:micro|mff)\b`)
		e.build = func(m []string) string { return "OptiPlex " + m[1] + " Micro" }
		t = append(t, e)
	}
	{
		// The Pro / Max / Ultra suffix is a different machine at a different price
		// (SER9 Pro vs SER9 MAX), so it is part of the model.
		e := entry(ClassSFF, "", `\bbeelink\s*(ser|sei|eq|gti)\s?(\d{1,2})(?:\s+(pro|max|ultra))?\b`)
		e.build = func(m []string) string {
			name := "Beelink " + strings.ToUpper(m[1]) + m[2]
			if m[3] != "" {
				name += " " + strings.ToUpper(m[3][:1]) + strings.ToLower(m[3][1:])
			}
			return name
		}
		t = append(t, e)
	}
	{
		e := entry(ClassSFF, "Minisforum MS-01", `\b(?:minisforum\s*)?ms-?01\b`)
		t = append(t, e)
	}
	{
		e := entry(ClassSFF, "", `\bminisforum\s*(um|hx|bd)\s?(\d{2,4})\b`)
		e.build = func(m []string) string { return "Minisforum " + strings.ToUpper(m[1]) + m[2] }
		t = append(t, e)
	}
	{
		// The NucBox prefix is dropped: "NucBox M7" and "M7" are the same machine.
		e := entry(ClassSFF, "", `\bgmktec\s+(?:nucbox\s+)?(evo-?[tx]\d|[gkm]\d{1,2}[a-z]?)(?:\s+(pro|plus|ultra|max))?\b`)
		e.build = func(m []string) string {
			name := "GMKtec " + strings.ToUpper(strings.ReplaceAll(m[1], "evo", "EVO-"))
			name = strings.ReplaceAll(name, "EVO--", "EVO-")
			if m[2] != "" {
				name += " " + strings.ToUpper(m[2][:1]) + strings.ToLower(m[2][1:])
			}
			return name
		}
		t = append(t, e)
	}
	{
		e := entry(ClassSFF, "", `\bacemagic\s+(am\d{1,2}|[fgkmw]\d[a-z]?|retro\s+x\d)(?:\s+(pro|plus|ultra|max))?\b`)
		e.build = func(m []string) string {
			name := "ACEMAGIC " + strings.ToUpper(strings.Join(strings.Fields(m[1]), " "))
			if m[2] != "" {
				name += " " + strings.ToUpper(m[2][:1]) + strings.ToLower(m[2][1:])
			}
			return name
		}
		t = append(t, e)
	}
	t = append(t, entry(ClassSFF, "NUC", `\b(?:intel\s*)?nuc\s?\d{0,2}\b`))
	// server: Dell PowerEdge and HPE ProLiant. Bay counts vary by SKU, so they
	// are read from the listing, never from here. A bare R-number is a Dell
	// server, but a bare T-number is also a ThinkPad or an HP thin client, so
	// the T series needs "PowerEdge" or "Dell" in front.
	{
		e := entry(ClassServer, "", `\b(?:(?:dell\s+)?poweredge\s*)?(r)(420|430|440|520|540|620|630|640|720|730|740|820|830)(xd)?\b`)
		e.build = func(m []string) string { return strings.ToUpper(m[1]) + m[2] + strings.ToLower(m[3]) }
		t = append(t, e)
	}
	{
		e := entry(ClassServer, "", `\b(?:(?:dell\s+)?poweredge|dell)\s*(t)(430|440|630|640)(xd)?\b`)
		e.build = func(m []string) string { return strings.ToUpper(m[1]) + m[2] + strings.ToLower(m[3]) }
		t = append(t, e)
	}
	{
		e := entry(ClassServer, "", `\b(?:proliant\s*|hp[e]?\s*)?dl\s?(20|60|160|180|325|360|380|385|560|580)\s*gen\s?(\d{1,2})\b`)
		e.build = func(m []string) string { return "DL" + m[1] + " Gen" + m[2] }
		t = append(t, e)
	}
	// Other server vendors sell under a chassis or board part number
	// ("Supermicro SYS-1029U-E1CR4", "ASUS RS500A-E11-RS12U"). The vendor must
	// come from this closed list and the listing must say "server": ASUS alone
	// also sells desktops. The part number is captured under a charset of
	// letters, digits, '-' and '/' with at least one digit, so the only listing
	// text that reaches the model is that bounded token.
	{
		e := entry(ClassServer, "", `\b(asus|gigabyte|tyan|asrock\s*rack|supermicro)\s+(?:(?:transport|thunder)\s+hx\s+)?([a-z0-9]{2,}(?:[-/][a-z0-9]+){0,5})\b`)
		e.need = serverWordsRe
		e.build = func(m []string) string {
			part := strings.ToUpper(m[2])
			if len(part) < 4 || !strings.ContainsAny(part, "0123456789") {
				return ""
			}
			vendor := map[string]string{"asus": "ASUS", "gigabyte": "Gigabyte", "tyan": "TYAN", "supermicro": "Supermicro"}[strings.ToLower(m[1])]
			if vendor == "" {
				vendor = "ASRock Rack"
			}
			return vendor + " " + part
		}
		t = append(t, e)
	}
	return t
}()

// findModel returns the first model-table row matching text, with its
// canonical name.
func findModel(text string) (modelEntry, string, bool) {
	for _, e := range models {
		m := e.re.FindStringSubmatch(text)
		if m == nil || (e.need != nil && !e.need.MatchString(text)) {
			continue
		}
		name := e.model
		if e.build != nil {
			name = e.build(m)
		}
		if name == "" { // build rejected the capture: keep looking
			continue
		}
		return e, name, true
	}
	return modelEntry{}, "", false
}

// --- chips ---

var (
	coreRe  = regexp.MustCompile(`(?i)\bi([3579])[- ]?(\d{4,5})(kf|hk|hx|k|f|h|u|t|g\d)?\b`)
	xeonERe = regexp.MustCompile(`(?i)(?:(\d)\s*x\s*)?(?:intel\s+)?(?:xeon\s+)?\be5-?\s?(26\d{2}|16\d{2})\s*(?:l\s*)?v([234])\b`)
	xeonSRe = regexp.MustCompile(`(?i)(?:(\d)\s*x\s*)?(?:intel\s+)?(?:xeon\s+)?(bronze|silver|gold|platinum)\s*(\d{4})([a-z]?)\b`)
	// Retail titles put a trademark sign after "Ryzen" and "Core" and space the
	// 2025 names ("Ryzen AI 9 HX 470", "Ryzen 7 H 255"): [TM/R] is allowed, then
	// either the 2025 form (h/hx + 3 digits) or the older 4-digit SKU.
	ryzenRe    = regexp.MustCompile(`(?i)\bryzen[™®\s]*(ai\s*)?([3579])\s*(pro\s+)?(?:(hx|h)\s*(\d{3})|(\d{4})(hs|hx|h|u|x3d|x|g|e)?|(\d{3}))\b`)
	ryzenMaxRe = regexp.MustCompile(`(?i)\bryzen[™®\s]*ai\s*max\s*\+?\s*(pro\s+)?(\d{3})\b`)
	ultraRe    = regexp.MustCompile(`(?i)\b(?:core[™®\s]*)?u[il]tra\s*(x?)([3579])\s*(\d{3}[a-z]{0,2})\b`)
	core1Re    = regexp.MustCompile(`(?i)\bcore[™®\s]*([357])\s+(\d{3})\b`)
	pentiumRe  = regexp.MustCompile(`(?i)\bpentium[®\s]*gold\s*(\d{4})\b`)
	epycRe     = regexp.MustCompile(`(?i)(?:(\d)\s*x\s*)?(?:amd\s+)?\bepyc\s*(\d(?:[a-z]\d{2}|\d{3})[a-z]?)\b`)
	threadRe   = regexp.MustCompile(`(?i)\bthreadripper\s+(pro\s+)?(\d{4}[a-z]{0,2})\b`)
	intelNRe   = regexp.MustCompile(`(?i)\b(?:intel\s+)?(?:processor\s+)?n(100|95|97|150|200|305|5095)\b`)
	appleRe    = regexp.MustCompile(`(?i)\bm([1-5])(?:\s+(pro|max|ultra))?\b`)
	dualRe     = regexp.MustCompile(`(?i)\b(dual|2)[- ]?(?:(?:intel|amd)\s+)?(?:cpu|socket|processor|xeon|epyc)\b`)
	quadRe     = regexp.MustCompile(`(?i)\b(quad|4)[- ]?(?:(?:intel|amd)\s+)?(?:cpu|socket|processor|xeon|epyc)\b`)
	singleRe   = regexp.MustCompile(`(?i)\b(single|1)[- ]?(?:(?:intel|amd)\s+)?(?:cpu|socket|processor|xeon|epyc)\b`)
)

// socketCount reads a stated socket count ("dual cpu", "2x"): 0 when unstated.
func socketCount(explicit, text string) int {
	if explicit != "" {
		return int(explicit[0] - '0')
	}
	switch {
	case dualRe.MatchString(text):
		return 2
	case quadRe.MatchString(text):
		return 4
	case singleRe.MatchString(text):
		return 1
	}
	return 0
}

// findChip returns the canonical chip and chip_gen for a listing of class
// cls, "" when none is stated. A Xeon without a stated socket count has no
// chip: the key needs the count and a guess would mix 1- and 2-socket prices.
func findChip(cls, text string) (chip, gen string) {
	if cls == ClassMac {
		if m := appleRe.FindStringSubmatch(text); m != nil {
			c := "M" + m[1]
			if m[2] != "" {
				c += " " + strings.ToUpper(m[2][:1]) + strings.ToLower(m[2][1:])
			}
			return c, "apple-m" + m[1]
		}
		return "", ""
	}
	// Every family is scanned and every match collected: a title offering two
	// chips ("Ryzen 5 7430U/Ryzen 7 5825U") is ambiguous, and a guess would pool
	// different machines under one key, so it has no chip.
	cands := map[string]string{}
	for _, f := range chipFamilies {
		for _, m := range f.re.FindAllStringSubmatch(text, -1) {
			if c, g := f.canon(m, text); c != "" {
				cands[c] = g
			}
		}
	}
	if len(cands) != 1 {
		return "", ""
	}
	for c, g := range cands {
		return c, g
	}
	return "", ""
}

type chipFamily struct {
	re    *regexp.Regexp
	canon func(m []string, text string) (chip, gen string)
}

var chipFamilies = []chipFamily{
	{coreRe, func(m []string, _ string) (string, string) {
		sfx := strings.ToUpper(m[3])
		digits := m[2]
		// 4-digit SKUs lead with the generation (8500T is 8th), except 11th
		// gen and later, whose 4-digit SKUs start with 1 (1165G7, 1235U).
		g := digits[:1]
		if len(digits) == 5 || digits[0] == '1' {
			g = digits[:2]
		}
		return "i" + m[1] + "-" + digits + sfx, "intel-" + g
	}},
	{ultraRe, func(m []string, _ string) (string, string) {
		return "Core Ultra " + strings.ToUpper(m[1]) + m[2] + " " + strings.ToUpper(m[3]), "intel-core-ultra"
	}},
	{core1Re, func(m []string, _ string) (string, string) { return "Core " + m[1] + " " + m[2], "" }},
	{pentiumRe, func(m []string, _ string) (string, string) { return "Pentium Gold " + m[1], "" }},
	{xeonERe, func(m []string, text string) (string, string) {
		n := socketCount(m[1], text)
		if n == 0 {
			return "", ""
		}
		return strconv.Itoa(n) + "x E5-" + m[2] + " v" + m[3], "xeon-e5-v" + m[3]
	}},
	{xeonSRe, func(m []string, text string) (string, string) {
		n := socketCount(m[1], text)
		if n == 0 {
			return "", ""
		}
		tier := strings.ToUpper(m[2][:1]) + strings.ToLower(m[2][1:])
		// The second digit of a Scalable SKU is its generation (4114 first,
		// 4214 second, 4314 third).
		return strconv.Itoa(n) + "x " + tier + " " + m[3] + strings.ToUpper(m[4]), "xeon-scalable-" + m[3][1:2]
	}},
	{epycRe, func(m []string, text string) (string, string) {
		// Like a Xeon, the key needs the socket count. No chip_gen.
		n := socketCount(m[1], text)
		if n == 0 {
			return "", ""
		}
		return strconv.Itoa(n) + "x EPYC " + strings.ToUpper(m[2]), ""
	}},
	{threadRe, func(m []string, _ string) (string, string) { return "Threadripper " + strings.ToUpper(m[1]) + m[2], "" }},
	{ryzenMaxRe, func(m []string, _ string) (string, string) {
		return "Ryzen AI Max+ " + strings.ToUpper(m[1]) + m[2], ""
	}},
	{ryzenRe, func(m []string, _ string) (string, string) {
		// No chip_gen: a Ryzen model number does not fix its Zen generation.
		name := "Ryzen "
		if m[1] != "" {
			name += "AI "
		}
		name += m[2] + " " + strings.ToUpper(m[3])
		switch {
		case m[4] != "": // "Ryzen AI 9 HX 470", "Ryzen 7 H 255"
			return name + strings.ToUpper(m[4]) + " " + m[5], ""
		case m[6] != "":
			return name + m[6] + strings.ToUpper(m[7]), ""
		}
		return name + m[8], ""
	}},
	{intelNRe, func(m []string, _ string) (string, string) { return "N" + m[1], "intel-n" }},
}
