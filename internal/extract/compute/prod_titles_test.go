package compute

import (
	"bufio"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/leftathome/nagus/internal/listing"
)

// TestProdTitles runs the extractor over REAL listing titles captured from
// prod on 2026-12-21 (the first serverpartdeals-servers and Beelink compute
// polls; 156 rows, 0 scored because 151 had no model_key). The file holds one
// title per distinct model_key plus every skipped shape (a second file holds
// the AceMagic and GMKtec stores, added the same day). The titles carry the
// trademark signs, em dashes and typos the retail stores emit ("UItra"): that
// is the point, so the file is not ASCII. Columns: class (or skip:<reason>),
// model, chip, model_key, title. An empty model_key asserts it stays absent.
func TestProdTitles(t *testing.T) {
	for _, name := range []string{"prod_titles_20261221.tsv", "prod_titles_acemagic_gmktec_20261221.tsv"} {
		t.Run(name, func(t *testing.T) { prodTitles(t, "testdata/"+name) })
	}
}

// The AceMagic / GMKtec file also holds titles that offer two chips
// ("Ryzen 5 7430U/Ryzen 7 5825U"): they must stay without a chip and key.
func prodTitles(t *testing.T, path string) {
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	n := 0
	for sc.Scan() {
		c := strings.Split(sc.Text(), "\t")
		if len(c) != 5 {
			t.Fatalf("bad fixture line: %q", sc.Text())
		}
		n++
		wantClass, wantModel, wantChip, wantKey, title := c[0], c[1], c[2], c[3], c[4]
		t.Run(title[:min(len(title), 60)], func(t *testing.T) {
			at, _, err := extract(t, New(), listing.Sanitized{Title: title})
			if reason, skip := strings.CutPrefix(wantClass, "skip:"); skip {
				var oos *OutOfScope
				if !errors.As(err, &oos) || oos.Reason != reason {
					t.Fatalf("want skip %q, got err=%v", reason, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for k, want := range map[string]string{"compute_class": wantClass, "model": wantModel, "chip": wantChip, "model_key": wantKey} {
				if got := at[k]; got != want {
					t.Errorf("%s = %q, want %q", k, got, want)
				}
			}
		})
	}
	if n < 30 {
		t.Fatalf("fixture has %d rows; truncated?", n)
	}
}

// A vendor name is not a server: ASUS sells desktops and laptops too.
func TestServerVendorNeedsServerWord(t *testing.T) {
	if _, _, err := extract(t, New(), listing.Sanitized{Title: "ASUS ExpertCenter D500SC-5 Desktop Tower"}); err == nil {
		t.Fatal("desktop with a vendor name and part number must not be a server")
	}
}
