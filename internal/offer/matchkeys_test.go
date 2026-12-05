package offer

import (
	"reflect"
	"testing"
)

func TestKeysFromText(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		codes      []string
		tb         string
	}{
		{"seagate", "Seagate Exos X16 ST16000NM001G 16TB 7200RPM SATA 6Gb/s 3.5in HDD", []string{"ST16000NM001G"}, "16"},
		{"hyphen kept whole", "WD Red WD60EFRX-68MYMN1 6TB NAS", []string{"WD60EFRX-68MYMN1"}, "6"},
		{"slash splits", "HGST ST8000NM0055/ST8000NM0045 8 TB", []string{"ST8000NM0055", "ST8000NM0045"}, "8"},
		{"lower case upper-cased", "st4000dm004 4tb", []string{"ST4000DM004"}, "4"},
		{"duplicates once", "ST4000DM004 ST4000DM004", []string{"ST4000DM004"}, ""},
		{"GB to TB", "Toshiba MG04ACA500E 500GB", []string{"MG04ACA500E"}, "0.5"},
		{"cache GB skipped", "HUS726T4TALA6L4 4TB 64GB cache", []string{"HUS726T4TALA6L4"}, "4"},
		{"two capacities none", "Lot 2x 4TB + 1x 8TB drives", nil, ""},
		{"link speed not capacity", "SAS 12Gb/s HDD", nil, ""},
		{"valid GTIN padded", "UPC 718037855578 drive", []string{"00718037855578"}, ""},
		{"GTIN spellings once", "718037855578 0718037855578", []string{"00718037855578"}, ""},
		{"invalid GTIN dropped", "UPC 718037855579 drive", nil, ""},
		{"digits not a GTIN dropped", "item 1234567 drive", nil, ""},
		{"measurements dropped", "12.0TB 7200RPM 3.5INCH 256MB", nil, "12"},
		{"hyphenated measurement dropped", "3.5-INCH 2.5-in", nil, ""},
		{"zero-width space separates", "ST16000\u200bNM001G", []string{"ST16000", "NM001G"}, ""},
		{"zero-width joiner removed", "ST16000\u200dNM001G", []string{"ST16000NM001G"}, ""},
		{"no letter is no code", "listed 2024-11-30 range 5400-7200", nil, ""},
		{"edge punctuation", "(ST16000NM001G).", []string{"ST16000NM001G"}, ""},
		{"no text", "", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := KeysFromText(tc.text, true)
			if !reflect.DeepEqual(k.Codes, tc.codes) || k.CapacityTB != tc.tb || !k.Vetted {
				t.Errorf("KeysFromText(%q) = %+v, want codes %v capacity %q", tc.text, k, tc.codes, tc.tb)
			}
		})
	}
}

func TestKeysFromTextBounded(t *testing.T) {
	k := KeysFromText("AB0001 AB0002 AB0003 AB0004 AB0005 AB0006 AB0007 AB0008 AB0009 AB0010", false)
	if len(k.Codes) != MaxMatchCodes || k.Codes[7] != "AB0008" {
		t.Errorf("codes = %v, want the first %d", k.Codes, MaxMatchCodes)
	}
}

func TestKeysFor(t *testing.T) {
	title := "Seagate ST16000NM001G 16TB"
	if k := KeysFor(title, ProductHint{}); k.Vetted || len(k.Codes) != 1 {
		t.Errorf("unvetted hint: %+v, want the title's codes, unvetted", k)
	}
	vetted := ProductHint{MPN: "ST18000NM000J", Vetted: true}
	if k := KeysFor(title, vetted); !k.Vetted || !reflect.DeepEqual(k.Codes, []string{"ST18000NM000J"}) {
		t.Errorf("vetted hint: %+v, want the hint's codes, vetted", k)
	}
	if k := KeysFor(title, ProductHint{Brand: "Seagate", Vetted: true}); k.Vetted || len(k.Codes) != 1 {
		t.Errorf("vetted hint with nothing to match: %+v, want the title, unvetted", k)
	}
	if k := KeysFor(title, ProductHint{MPN: "ST18000NM000J"}); k.Vetted || k.Codes[0] != "ST16000NM001G" {
		t.Errorf("unvetted hint is not used: %+v", k)
	}
	declared := ProductHint{MPN: " mz-77e500b/am ", GTIN: "718037855578", Text: "Samsung MZ-77E500B 500GB", Vetted: true}
	want := []string{"MZ-77E500B/AM", "00718037855578", "MZ-77E500B"}
	if k := KeysFor(title, declared); !k.Vetted || !reflect.DeepEqual(k.Codes, want) || k.CapacityTB != "0.5" {
		t.Errorf("declared mpn and gtin: %+v, want codes %v held whole, first", k, want)
	}
	for _, mpn := range []string{"WD 40", "N/A", "Unknown", "DOES-NOT-APPLY", "https://x.test/ST1", "a1@x.test", "bit.ly/3xYz9"} {
		if k := KeysFor(title, ProductHint{MPN: mpn, Vetted: true}); k.Vetted || k.Codes[0] != "ST16000NM001G" {
			t.Errorf("declared mpn %q: %+v, want the title's codes", mpn, k)
		}
	}
	// A vetted capacity alone does not replace the title's codes.
	if k := KeysFor(title, ProductHint{Brand: "Seagate", Model: "Exos X16 16TB", Text: "Exos 16TB", Vetted: true}); k.Vetted || k.Codes[0] != "ST16000NM001G" {
		t.Errorf("vetted capacity, no codes: %+v, want the title's codes", k)
	}
	// The model is not a part number.
	if k := KeysFor(title, ProductHint{Model: "X16-AB12", Text: "ST20000NM007D", Vetted: true}); !reflect.DeepEqual(k.Codes, []string{"ST20000NM007D"}) {
		t.Errorf("model tokenized: %+v", k)
	}
}

func TestMatchKeysReplaces(t *testing.T) {
	v := MatchKeys{Codes: []string{"AB0001"}, Vetted: true}
	u := MatchKeys{Codes: []string{"AB0002"}}
	for _, tc := range []struct {
		name     string
		new, old MatchKeys
		want     bool
	}{
		{"into nothing", u, MatchKeys{}, true},
		{"vetted over unvetted", v, u, true},
		{"unvetted over vetted", u, v, false},
		{"unvetted over unvetted", u, u, true},
		{"empty never erases", MatchKeys{Vetted: true}, u, false},
		{"capacity only counts", MatchKeys{CapacityTB: "4"}, MatchKeys{}, true},
	} {
		if got := tc.new.Replaces(tc.old); got != tc.want {
			t.Errorf("%s: Replaces = %v, want %v", tc.name, got, tc.want)
		}
	}
}
