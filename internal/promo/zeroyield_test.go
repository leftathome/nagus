package promo

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/leftathome/nagus/internal/connector/imapmail"
	"github.com/leftathome/nagus/internal/deal"
)

// nagus-bpn. Placeholder only: a sender on the profile's retailer domain.
const totalwineSender = "placeholder@email-totalwine.com"

// logSink collects log lines for assertions.
type logSink struct {
	mu    sync.Mutex
	lines []string
}

func (l *logSink) logf(t *testing.T) func(string, ...any) {
	return func(f string, a ...any) {
		s := fmt.Sprintf(f, a...)
		t.Log(s)
		l.mu.Lock()
		l.lines = append(l.lines, s)
		l.mu.Unlock()
	}
}

func (l *logSink) matching(sub string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, s := range l.lines {
		if strings.Contains(s, sub) {
			out = append(out, s)
		}
	}
	return out
}

// pngOf is a plain PNG of w x h (a Movable Ink placeholder is 1x1).
func pngOf(w, h int) []byte {
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, w, h)))
	return b.Bytes()
}

// The rejected images are tallied by host only, bounded, from the captured
// Total Wine mail: its 7 header/nav/hero images on image.email-totalwine.com
// and its open pixel on click.email-totalwine.com.
func TestSelectRejectedHostsTotalWine(t *testing.T) {
	sel := SelectImages(fixture(t, "totalwine.html"), mustProfile(t, "totalwine"))
	want := map[string]int{"image.email-totalwine.com": 7, "click.email-totalwine.com": 1}
	if fmt.Sprint(sel.RejectedHosts) != fmt.Sprint(want) {
		t.Fatalf("rejected hosts %v, want %v", sel.RejectedHosts, want)
	}
	if sel.Skipped[SkipImageHost] != 8 {
		t.Fatalf("image_host_not_allowed %d, want 8", sel.Skipped[SkipImageHost])
	}
}

func TestSelectRejectedHostsBounded(t *testing.T) {
	var doc strings.Builder
	doc.WriteString("<html><body>")
	for i := 0; i < 7; i++ {
		fmt.Fprintf(&doc, `<img src="https://h%d.example.com/a.png?t=SECRET" width="300" height="300">`, i)
	}
	// Not a plain DNS name: never logged as written.
	doc.WriteString(`<img src="https://[::1]/a.png" width="300" height="300">`)
	doc.WriteString(`<img src="https://` + strings.Repeat("a", 70) + `.example.com/a.png" width="300" height="300">`)
	doc.WriteString("</body></html>")
	sel := SelectImages(doc.String(), mustProfile(t, "totalwine"))
	if len(sel.RejectedHosts) != MaxLoggedHosts+1 {
		t.Fatalf("rejected hosts %v: want %d named + other", sel.RejectedHosts, MaxLoggedHosts)
	}
	if sel.RejectedHosts[OtherHost] != 3+2 {
		t.Fatalf("other %d, want 5 (3 over the cap, 2 not plain)", sel.RejectedHosts[OtherHost])
	}
	for h := range sel.RejectedHosts {
		if strings.ContainsAny(h, "/?=[:") {
			t.Fatalf("logged host %q carries more than a host", h)
		}
	}
}

// A too-small image's decoded size travels with the refusal.
func TestFetchSmallImageReportsSize(t *testing.T) {
	w := newWorld(t)
	w.handle("mi.totalwine.com", func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "image/png")
		_, _ = rw.Write(pngOf(1, 1))
	})
	f := &Fetcher{Client: w.client(), Backoff: func(int) time.Duration { return 0 }}
	hosts := []string{"mi.totalwine.com"}
	_, err := f.FetchImage(context.Background(), "https://mi.totalwine.com/pixel.png", hosts)
	fe, ok := err.(*FetchError)
	if !ok || fe.Reason != DropSmallImage || fe.Width != 1 || fe.Height != 1 {
		t.Fatalf("pixel: %#v", err)
	}
	// A wide, short strip over the byte floor: still refused, with its size.
	strip := testImageRect(300, 40)
	if len(strip) < MinImageBytes {
		t.Fatalf("strip is %d bytes, under the byte floor: the test would not reach the size check", len(strip))
	}
	w.handle("mi.totalwine.com", func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "image/png")
		_, _ = rw.Write(strip)
	})
	_, err = f.FetchImage(context.Background(), "https://mi.totalwine.com/strip.png", hosts)
	fe, ok = err.(*FetchError)
	if !ok || fe.Reason != DropSmallImage || fe.Width != 300 || fe.Height != 40 {
		t.Fatalf("strip: %#v", err)
	}
}

// testImageRect is a noisy PNG of w x h, too noisy to compress under the
// byte floor.
func testImageRect(w, h int) []byte {
	full, err := png.Decode(bytes.NewReader(testImage(9, max(w, h))))
	if err != nil {
		panic(err)
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, full.At(x, y))
		}
	}
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return b.Bytes()
}

// The production shape of nagus-bpn, end to end through the real imap
// connector: a DKIM-signed Total Wine mail whose two Movable Ink tiles
// answer 1x1 placeholders and whose third image holds no product. The
// per-message line names the rejected hosts and the placeholder sizes (and
// no URL), the poll gauges read 1 message -> 0 offers, and the warning is
// logged once for the episode, not on every poll.
func TestTotalWineZeroYieldIsVisible(t *testing.T) {
	r := newPRig(t, rigOpts{profile: "totalwine", category: deal.CategoryWine}, "totalwine.html")
	if len(r.cands) != 3 {
		t.Fatalf("candidates %d", len(r.cands))
	}
	first, _ := url.Parse(r.cands[0].Src)
	r.w.handle("mi.totalwine.com", func(rw http.ResponseWriter, req *http.Request) {
		rw.Header().Set("Content-Type", "image/png")
		if req.URL.RequestURI() == first.RequestURI() {
			_, _ = rw.Write(testImage(0, 120)) // read: the fake model finds no product
			return
		}
		_, _ = rw.Write(pngOf(1, 1))
	})
	logs := &logSink{}
	r.p.cfg.Logf = logs.logf(t)

	keys := dkimKeys{}
	mail := keys.sign(t, htmlMail("tw-1@example.com", totalwineSender, fixture(t, "totalwine.html")), "email-totalwine.com")
	host, port := imapServer(t, []string{mail})
	conn, err := imapmail.NewConnector(imapmail.Config{
		Name: "promo-totalwine", Host: host, Port: port, TLS: "none",
		Username: testMailbox, Password: "pw", Senders: []string{totalwineSender}, Parser: r.p, LookupTXT: keys.lookupTXT,
		Now: func() time.Time { return testNow }, Logf: logs.logf(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	src := &Source{Inner: conn, Parser: r.p}
	r.m.Register(src.SourceID())

	for poll := 0; poll < 3; poll++ {
		raws, err := src.Fetch(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(raws) != 0 || !src.FetchComplete() {
			t.Fatalf("poll %d: %d offers, complete %v", poll, len(raws), src.FetchComplete())
		}
	}
	if msgs, offers := r.m.LastPoll(src.SourceID()); msgs != 1 || offers != 0 {
		t.Fatalf("last poll %d messages -> %d offers", msgs, offers)
	}
	lines := logs.matching("images seen=")
	if len(lines) != 1 {
		t.Fatalf("per-message lines %d, want 1 (later polls are cached): %v", len(lines), lines)
	}
	line := lines[0]
	for _, want := range []string{
		"drops={hidden=1,image_host_not_allowed=8,image_too_small=2,no_product=1}",
		"rejected_hosts={click.email-totalwine.com=1,image.email-totalwine.com=7}",
		"small=[1x1,1x1]",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("per-message line lacks %q: %s", want, line)
		}
	}
	for _, leak := range []string{"REDACTED", "?t=", "/lib/", "tok00", "Advent"} {
		if strings.Contains(line, leak) {
			t.Errorf("per-message line carries mail content %q: %s", leak, line)
		}
	}
	if w := logs.matching("WARNING"); len(w) != 1 || !strings.Contains(w[0], "1 message(s) this poll produced 0 offers") {
		t.Fatalf("zero-yield warnings %v, want exactly one over three polls", w)
	}
	var buf bytes.Buffer
	r.m.WriteMetrics(&buf)
	for _, want := range []string{
		`nagus_promo_last_poll_messages{source="imap:promo-totalwine"} 1`,
		`nagus_promo_last_poll_offers{source="imap:promo-totalwine"} 0`,
	} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("metrics missing %q", want)
		}
	}
}

// The warning starts only on a complete poll, ends when offers return, and
// a poll with no mail neither starts nor ends it.
func TestZeroYieldWarningEpisodes(t *testing.T) {
	r := newPRig(t, rigOpts{profile: "totalwine", category: deal.CategoryWine}, "totalwine.html")
	logs := &logSink{}
	r.p.cfg.Logf = logs.logf(t)
	poll := func(msgs, offers int, deferred bool) {
		r.p.startPoll()
		r.p.mu.Lock()
		r.p.pollMsgs, r.p.deferred = msgs, deferred
		r.p.mu.Unlock()
		r.p.endPoll(offers)
	}
	count := func(sub string) int { return len(logs.matching(sub)) }

	poll(2, 0, true) // deferred: reads still owed, no warning yet
	if count("WARNING") != 0 {
		t.Fatal("a deferred poll started the warning")
	}
	poll(2, 0, false)
	poll(2, 0, false)
	poll(0, 0, false) // no mail: no change either way
	if count("WARNING") != 1 || count("offers again") != 0 {
		t.Fatalf("warnings %d, cleared %d", count("WARNING"), count("offers again"))
	}
	poll(2, 3, false)
	if count("offers again: 2 message(s) -> 3 offer(s)") != 1 {
		t.Fatalf("recovery not logged: %v", logs.lines)
	}
	poll(2, 0, false)
	if count("WARNING") != 2 {
		t.Fatal("a new episode was not warned")
	}
	if m, o := r.m.LastPoll(r.src); m != 2 || o != 0 {
		t.Fatalf("last poll %d -> %d", m, o)
	}
}
