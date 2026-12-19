package compute

import (
	"regexp"
	"strconv"
	"strings"
)

// Bounds from the design's schema table. A value outside them is treated as a
// misparse and left absent, never clamped.
const (
	maxRAMGB     = 4096
	maxStorageGB = 1000000
	maxBays      = 128
)

var (
	// sizeRe finds a capacity, with an optional "<n>x" count in front. The unit
	// must end at a word boundary so "10GbE" and "6Gb/s" are not capacities
	// (the second is excluded below).
	sizeRe = regexp.MustCompile(`(?i)(?:(\d{1,2})\s*x\s*)?(\d+(?:\.\d+)?)\s*(tb|gb)\b(?:\s*/\s*s)?`)

	ramAfterRe  = regexp.MustCompile(`(?i)^[\s,;:()/-]*(?:(?:ddr\d\w*|lpddr\d\w*|ecc|reg(?:istered)?|so-?dimm|[ur]dimm|\d{4}\s*(?:mt/s|mhz))[\s,;:()/-]*)*(?:ram|memory|ddr\d|lpddr\d|dimms?|unified)\b`)
	ramBeforeRe = regexp.MustCompile(`(?i)(?:ram|memory)[\s:=-]*$`)
	gpuAfterRe  = regexp.MustCompile(`(?i)^[\s,;:()/-]*(?:gddr\d?|vram|gpu|graphics|video)\b`)

	ssdWord  = `ssds?|nvme|m\.2|emmc|flash|solid[- ]state|micro-?sd|sd card`
	hddWord  = `hdds?|hard (?:drive|disk)s?|sas|spinning|7200\s*rpm`
	anyStore = `storage|drives?|disk|sata|` + ssdWord + `|` + hddWord
	storAft  = regexp.MustCompile(`(?i)^[\s,;:()/-]*(?:(?:sata|sas|nvme|pcie|m\.2|2\.5"?|3\.5"?|enterprise|internal|solid[- ]state)[\s,;:()/-]*)*(` + anyStore + `)\b`)
	storBef  = regexp.MustCompile(`(?i)(` + anyStore + `)[\s:=-]*$`)
	ssdRe    = regexp.MustCompile(`(?i)\b(?:` + ssdWord + `)\b`)
	hddRe    = regexp.MustCompile(`(?i)\b(?:` + hddWord + `)\b`)

	bareRe      = regexp.MustCompile(`(?i)\bbare[- ]?bones?\b|\bbarebone\b`)
	noRAMRe     = regexp.MustCompile(`(?i)\b(?:no|without|w/o)\s+(?:ram|memory)\b|\bram\s*[:=]?\s*none\b`)
	noStorageRe = regexp.MustCompile(`(?i)\b(?:no|without|w/o)\s+(?:(?:ssd|hdd|nvme|hard drives?|drives?|storage|disks?|hdds?)(?:\s*[/,]\s*(?:ssd|hdd|nvme|hard drives?|drives?|storage))*)\b`)
	baysRe      = regexp.MustCompile(`(?i)\b(\d{1,3})\s*[- ]?bays?\b|\b(\d{1,3})\s*x\s*(?:2\.5|3\.5)\b`)
)

// specs are the parsed RAM and storage of one listing. A field is set only
// when the listing supports it: unknown stays absent, "none" is a present 0.
type specs struct {
	ramGB, storageGB   int
	hasRAM, hasStorage bool
	storageKind        string // ssd | hdd | mixed | "" (unknown)
}

type sizeTok struct {
	start, end int
	gb         float64 // total, after the "n x" count
	role       byte    // 'r' ram, 's' storage, 0 unlabeled
	kind       string  // for storage: ssd | hdd | ""
}

// parseSpecs reads RAM and storage from text (the Shopify variant title first,
// then the listing title). cls steers the fallbacks: an SBC's lone size is its
// RAM; the first of two unlabeled sizes is RAM and the second storage.
func parseSpecs(cls, text string, bundle bool) specs {
	var out specs
	toks := scanSizes(text)
	consumed := 0
	for i := range toks {
		t := &toks[i]
		prevEnd := consumed
		if i > 0 && toks[i-1].end > prevEnd {
			prevEnd = toks[i-1].end
		}
		nextStart := len(text)
		if i+1 < len(toks) {
			nextStart = toks[i+1].start
		}
		before := text[prevEnd:t.start]
		after := text[t.end:nextStart]
		// A keyword right before the size wins ("RAM 16GB"), unless the
		// previous size already used it.
		if loc := ramBeforeRe.FindStringIndex(before); loc != nil {
			t.role = 'r'
		} else if m := storBef.FindStringSubmatch(before); m != nil {
			t.role, t.kind = 's', kindOf(m[1])
		} else if loc := ramAfterRe.FindStringIndex(after); loc != nil {
			t.role = 'r'
			consumed = t.end + loc[1]
		} else if m := storAft.FindStringSubmatchIndex(after); m != nil {
			t.role, t.kind = 's', kindOf(after[m[2]:m[3]])
			consumed = t.end + m[1]
		}
	}
	var unl []*sizeTok
	for i := range toks {
		t := &toks[i]
		switch t.role {
		case 'r':
			out.ramGB += int(t.gb + 0.5)
			out.hasRAM = true
		case 's':
			out.storageGB += int(t.gb + 0.5)
			out.hasStorage = true
		default:
			unl = append(unl, t)
		}
	}
	// None is a stated fact: a barebone has no RAM and no drives.
	if bareRe.MatchString(text) || noRAMRe.MatchString(text) {
		if !out.hasRAM {
			out.ramGB, out.hasRAM = 0, true
		}
	}
	if bareRe.MatchString(text) || noStorageRe.MatchString(text) {
		if !out.hasStorage {
			out.storageGB, out.hasStorage = 0, true
		}
	}
	// Unlabeled sizes: only the conventional orders, never a guess.
	switch {
	case len(unl) == 1 && !out.hasRAM && (out.hasStorage || cls == ClassSBC):
		out.ramGB, out.hasRAM = int(unl[0].gb+0.5), true
	case len(unl) == 2 && !out.hasRAM && !out.hasStorage && cls != ClassSBC && unl[0].gb <= unl[1].gb:
		out.ramGB, out.hasRAM = int(unl[0].gb+0.5), true
		out.storageGB, out.hasStorage = int(unl[1].gb+0.5), true
	}
	// Storage kind: only when every labeled storage token names one.
	kinds := map[string]bool{}
	unknownKind := false
	for _, t := range toks {
		if t.role != 's' {
			continue
		}
		if t.kind == "" {
			unknownKind = true
		} else {
			kinds[t.kind] = true
		}
	}
	switch {
	case unknownKind || len(kinds) == 0:
	case len(kinds) > 1:
		out.storageKind = "mixed"
	default:
		for k := range kinds {
			out.storageKind = k
		}
	}
	// A bare single board computer has no storage (class rule); a kit's
	// contents are not stated, so its storage stays unknown.
	if cls == ClassSBC && !out.hasStorage && !bundle {
		out.storageGB, out.hasStorage = 0, true
	}
	if out.ramGB > maxRAMGB {
		out.ramGB, out.hasRAM = 0, false
	}
	if out.storageGB > maxStorageGB {
		out.storageGB, out.hasStorage, out.storageKind = 0, false, ""
	}
	if !out.hasStorage || out.storageGB == 0 {
		out.storageKind = ""
	}
	return out
}

func kindOf(word string) string {
	switch {
	case ssdRe.MatchString(word):
		return "ssd"
	case hddRe.MatchString(word):
		return "hdd"
	}
	return ""
}

// scanSizes lists every capacity in text that is not a link speed or a GPU's
// memory.
func scanSizes(text string) []sizeTok {
	var out []sizeTok
	for _, m := range sizeRe.FindAllStringSubmatchIndex(text, -1) {
		whole := text[m[0]:m[1]]
		if strings.HasSuffix(strings.ReplaceAll(whole, " ", ""), "/s") {
			continue
		}
		end := m[1]
		if gpuAfterRe.MatchString(text[end:]) {
			continue
		}
		n, err := strconv.ParseFloat(text[m[4]:m[5]], 64)
		if err != nil {
			continue
		}
		if strings.EqualFold(text[m[6]:m[7]], "tb") {
			n *= 1000
		}
		if m[2] >= 0 {
			if c, err := strconv.Atoi(text[m[2]:m[3]]); err == nil && c > 0 {
				n *= float64(c)
			}
		}
		out = append(out, sizeTok{start: m[0], end: end, gb: n})
	}
	return out
}

// statedBays reads a drive-bay count from the listing ("8 bay", "12x3.5").
func statedBays(text string) (int, bool) {
	m := baysRe.FindStringSubmatch(text)
	if m == nil {
		return 0, false
	}
	s := m[1]
	if s == "" {
		s = m[2]
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > maxBays {
		return 0, false
	}
	return n, true
}
