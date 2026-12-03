package inventory

import (
	"context"
	"testing"
)

// TestPoolPacksDynamic: a pool the driver publishes with counters packs (the
// choice of a card changes what stays free), and so does a Pool not built by
// Build, which keeps today's behaviour (decision 26).
func TestPoolPacksDynamic(t *testing.T) {
	t.Parallel()
	p, err := Build(context.Background(), simClass(), driver, simCards(2, 4), allocated("gpu-0-partition-0"), opts)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Packs() {
		t.Error("built pool with counters: Packs() = false, want true")
	}
	if !(&Pool{}).Packs() {
		t.Error("a Pool not built by Build: Packs() = false, want true")
	}
}
