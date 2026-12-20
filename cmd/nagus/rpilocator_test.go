package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/leftathome/nagus/internal/offer"
	"github.com/leftathome/nagus/internal/store"
)

func rpiConfig(t *testing.T, source string) (RunConfig, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.json")
	body := `{"sources":[` + source + `],"categories":{"hdd":{}}}`
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return LoadRunConfig(p)
}

func TestRpilocatorIntervalFloorFailsStartup(t *testing.T) {
	for _, iv := range []string{`"intervalMinutes":0`, `"intervalMinutes":-5`, `"fixture":"x"`} {
		_, err := rpiConfig(t, `{"name":"rpi","type":"rpilocator",`+iv+`}`)
		if err == nil || !strings.Contains(err.Error(), "at least 1") {
			t.Fatalf("%s: want interval error, got %v", iv, err)
		}
	}
	if _, err := rpiConfig(t, `{"name":"rpi","type":"rpilocator","intervalMinutes":1}`); err != nil {
		t.Fatalf("1 minute is the floor and must load: %v", err)
	}
}

func TestRpilocatorIsOfferOnly(t *testing.T) {
	_, err := rpiConfig(t, `{"name":"rpi","type":"rpilocator","intervalMinutes":5,"category":"hdd"}`)
	if err == nil || !strings.Contains(err.Error(), "offer-only") {
		t.Fatalf("want offer-only error, got %v", err)
	}
}

// Fixture feed -> real config loader -> buildIngester -> offers; a link
// outside rpilocator.com is dropped and counted; a malformed feed afterwards
// expires nothing even when every offer is long past its expiry window.
func TestRpilocatorFixtureToOffers(t *testing.T) {
	feed, err := filepath.Abs("../../internal/connector/rpilocator/testdata/feed.xml")
	if err != nil {
		t.Fatal(err)
	}
	good, err := os.ReadFile(feed)
	if err != nil {
		t.Fatal(err)
	}
	// Synthetic (not from the live feed): a retailer link rpilocator never
	// emits, to exercise the host policy.
	bad := strings.Replace(string(good), "https://rpilocator.com?vendor=", "https://evil.example.test/x?vendor=", 1)
	path := filepath.Join(t.TempDir(), "feed.xml")
	if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	rc, err := rpiConfig(t, `{"name":"rpi","type":"rpilocator","intervalMinutes":1,"fixture":`+quote(path)+`}`)
	if err != nil {
		t.Fatal(err)
	}
	offers := offer.NewMemoryStore()
	ing, err := buildIngester(rc.Sources[0], CategoryConfig{}, store.NewMemoryStore(), categoryOpts{offers: offers})
	if err != nil {
		t.Fatalf("buildIngester: %v", err)
	}
	// The connector stamps offers with the wall clock, so the test clock starts there.
	now := time.Now()
	ing.Now = func() time.Time { return now }
	res, err := ing.Ingest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.OffersRecorded != 6 || offers.Len() != 6 {
		t.Fatalf("recorded %d, stored %d, want 6", res.OffersRecorded, offers.Len())
	}
	if res.URLsDropped != 1 {
		t.Fatalf("URLsDropped = %d, want 1", res.URLsDropped)
	}

	// Malformed feed 10 minutes later (past 3 intervals): error, no expiry.
	if err := os.WriteFile(path, []byte("<html>blocked</html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	now = now.Add(10 * time.Minute)
	if _, err := ing.Ingest(context.Background()); err == nil {
		t.Fatal("malformed feed must be an ingest error")
	}
	active, err := offers.Query(context.Background(), offer.Query{SourceID: "rpilocator:rpi"})
	if err != nil || len(active) != 6 {
		t.Fatalf("after malformed feed: %d active offers (err %v), want 6", len(active), err)
	}

	// Control: a good feed at the same later time DOES expire (the connector stamps wall-clock
	// SeenAt, so even the refreshed offer is past the faked window),
	// proving the check above could have failed.
	one := string(good)[:strings.Index(string(good), "</item>")+len("</item>")] + "</channel></rss>"
	if err := os.WriteFile(path, []byte(one), 0o600); err != nil {
		t.Fatal(err)
	}
	if res, err = ing.Ingest(context.Background()); err != nil || res.OffersExpired == 0 {
		t.Fatalf("control: expired %d (err %v), want > 0", res.OffersExpired, err)
	}
}
