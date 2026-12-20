// Package rpilocator reads rpilocator.com's public RSS stock feed (nagus-xlpp).
//
// Each item is a stock event ("Stock Alert (US): Raspberry Pi 5 is In Stock at
// Adafruit"). nagus collects them as OFFER-ONLY records (no category, so no
// item, no ping): v1 learns their volume and shape before any alerting is
// decided.
//
// Terms (checked 2026-12-15): the feed is allowed for personal use at no more
// than ONE request per minute. That floor is enforced here, in the connector,
// and again in config validation; nothing configurable lowers it. The feed is
// untrusted input: the typed aspects below are shape-checked, and the free
// text goes to the glovebox gate like any listing. Links point at
// rpilocator.com itself; the source's URL policy pins them there.
package rpilocator

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/leftathome/nagus/internal/connector/webfetch"
	"github.com/leftathome/nagus/internal/listing"
)

// SourceID is the connector family; a configured source is "rpilocator:<Name>".
const SourceID = "rpilocator"

// DefaultFeedURL is the public feed.
const DefaultFeedURL = "https://rpilocator.com/feed/"

// MinInterval is the terms-of-use floor between requests.
const MinInterval = time.Minute

// ErrTooSoon is returned, with no request made, when Fetch is called inside
// MinInterval of the previous request.
var ErrTooSoon = errors.New("rpilocator: under the 1 request/minute floor")

var (
	countryRE = regexp.MustCompile(`^[A-Z]{2}$`)
	tokenRE   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,40}$`)
)

// Config configures the connector.
type Config struct {
	// Name is the operator-chosen source name.
	Name string
	// FeedURL overrides DefaultFeedURL (tests).
	FeedURL string
	// FixturePath reads the feed from a file instead of the network.
	FixturePath string
	Fetch       *webfetch.Client
	Now         func() time.Time
	Logf        func(string, ...any)
}

// Connector implements listing.Connector.
type Connector struct {
	cfg          Config
	mu           sync.Mutex
	last         time.Time // start of the last network request
	lastComplete bool
}

// NewConnector fills defaults. A 429 is never retried inside Fetch: a retry
// would be a second request inside the minute.
func NewConnector(cfg Config) *Connector {
	if cfg.FeedURL == "" {
		cfg.FeedURL = DefaultFeedURL
	}
	if cfg.Fetch == nil {
		cfg.Fetch = &webfetch.Client{MaxRetries: -1}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Connector{cfg: cfg}
}

// SourceID returns "rpilocator:<Name>".
func (c *Connector) SourceID() string { return SourceID + ":" + c.cfg.Name }

// FetchComplete reports whether the last Fetch decoded the whole feed.
func (c *Connector) FetchComplete() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastComplete
}

type feed struct {
	Channel *struct {
		Items []item `xml:"item"`
	} `xml:"channel"`
}

type item struct {
	Title       string   `xml:"title"`
	Description string   `xml:"description"`
	Link        string   `xml:"link"`
	Categories  []string `xml:"category"`
	GUID        string   `xml:"guid"`
}

// Fetch reads the feed and returns one Raw per stock event.
func (c *Connector) Fetch(ctx context.Context) ([]listing.Raw, error) {
	c.mu.Lock()
	c.lastComplete = false
	now := c.cfg.Now()
	if c.cfg.FixturePath == "" {
		if !c.last.IsZero() && now.Sub(c.last) < MinInterval {
			c.mu.Unlock()
			return nil, ErrTooSoon
		}
		// Counted at the attempt, so a failed request also spends the minute.
		// shortcut: in memory only, a restart forgets it; upgrade if crash
		// loops ever matter (the pod restarts rarely).
		c.last = now
	}
	c.mu.Unlock()

	var data []byte
	var err error
	if c.cfg.FixturePath != "" {
		data, err = os.ReadFile(c.cfg.FixturePath)
	} else {
		data, err = c.cfg.Fetch.Get(ctx, c.cfg.FeedURL, nil)
	}
	if err != nil {
		return nil, fmt.Errorf("rpilocator %s: %w", c.cfg.Name, err)
	}
	var f feed
	if err := xml.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("rpilocator %s: feed shape changed or not RSS: %w", c.cfg.Name, err)
	}
	// An empty feed is treated as a broken one: the live feed always carries a
	// window of recent events, and "0 events" would otherwise let expiry
	// withdraw every offer.
	if f.Channel == nil || len(f.Channel.Items) == 0 {
		return nil, fmt.Errorf("rpilocator %s: feed has no items (shape changed?)", c.cfg.Name)
	}
	var out []listing.Raw
	skipped := 0
	for _, it := range f.Channel.Items {
		if strings.TrimSpace(it.GUID) == "" || strings.TrimSpace(it.Title) == "" {
			skipped++
			continue
		}
		out = append(out, c.raw(it, now))
	}
	if skipped > 0 && c.cfg.Logf != nil {
		c.cfg.Logf("rpilocator %s: %d events, skipped %d with no guid or title", c.cfg.Name, len(out), skipped)
	}
	c.mu.Lock()
	c.lastComplete = true
	c.mu.Unlock()
	return out, nil
}

// raw maps one event. The feed lists categories as vendor, country, model;
// each is kept only if it has that shape, so a hostile value cannot ride in
// an aspect.
func (c *Connector) raw(it item, now time.Time) listing.Raw {
	aspects := map[string]string{}
	cat := func(i int) string {
		if i < len(it.Categories) {
			return strings.TrimSpace(it.Categories[i])
		}
		return ""
	}
	if v := cat(0); tokenRE.MatchString(v) {
		aspects["vendor"] = v
	}
	if v := cat(1); countryRE.MatchString(v) {
		aspects["country"] = v
	}
	if v := cat(2); tokenRE.MatchString(v) {
		aspects["sbc_model"] = v
	}
	return listing.Raw{
		SourceID:  c.SourceID(),
		SourceKey: strings.TrimSpace(it.GUID),
		SourceURL: strings.TrimSpace(it.Link),
		Title:     strings.TrimSpace(it.Title),
		Body:      strings.TrimSpace(it.Description),
		Aspects:   aspects,
		SeenAt:    now,
	}
}
