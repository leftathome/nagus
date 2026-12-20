package compute

import (
	"fmt"
	"io"
	"sort"
	"sync"
)

// Classes are the compute_class label values of the metric; items with no
// class attribute count under "unknown".
var Classes = []string{"server", "sff", "sbc", "mac", "unknown"}

// Tally holds the outcome counts of the latest whole-category surface pass:
// nagus_compute_items{class,outcome}, a gauge of stored items.
type Tally struct {
	mu     sync.Mutex
	counts map[[2]string]int
	set    bool
}

// Set replaces the counts with those of one pass, keyed {class, outcome}.
func (t *Tally) Set(counts map[[2]string]int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.counts, t.set = counts, true
}

// Get returns the count for one class and outcome.
func (t *Tally) Get(class, outcome string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.counts[[2]string{class, outcome}]
}

// WriteMetrics renders the gauge, every class x outcome series including
// zeros so the series are stable. Nothing is written before the first pass.
func (t *Tally) WriteMetrics(w io.Writer) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.set {
		return
	}
	fmt.Fprintf(w, "# HELP nagus_compute_items Stored compute items by class and scoring outcome, as of the latest surface pass over the whole category.\n")
	fmt.Fprintf(w, "# TYPE nagus_compute_items gauge\n")
	for _, c := range Classes {
		for _, o := range Outcomes {
			fmt.Fprintf(w, "nagus_compute_items{class=%q,outcome=%q} %d\n", c, o, t.counts[[2]string{c, o}])
		}
	}
}

// Summary renders a pass's counts for the log, outcomes sorted.
func Summary(counts map[[2]string]int) string {
	by := map[string]int{}
	total := 0
	for k, n := range counts {
		by[k[1]] += n
		total += n
	}
	keys := make([]string, 0, len(by))
	for k := range by {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := fmt.Sprintf("considered=%d", total)
	for _, k := range keys {
		out += fmt.Sprintf(" %s=%d", k, by[k])
	}
	return out
}
