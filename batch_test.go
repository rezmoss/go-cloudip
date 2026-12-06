package cloudip

import (
	"net/netip"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rezmoss/go-cloudip/internal/source"
)

func batchTestState(t *testing.T, provider string) *detectorState {
	t.Helper()
	state, err := buildState(&source.Database{
		Providers: []string{provider, "azure"},
		Ranges: []source.Range{
			{CIDR: "192.0.2.0/24", Provider: 0, Region: "test-region", Service: "TEST"},
			{CIDR: "2001:db8::/32", Provider: 1, Service: "V6"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func TestLookupBatchOrderAndMisses(t *testing.T) {
	d := &Detector{}
	d.state.Store(batchTestState(t, "aws"))
	ips := []string{"192.0.2.5", "bad-ip", "2001:db8::1", "203.0.113.5", "192.0.2.5", "::ffff:192.0.2.5"}
	results := d.LookupBatch(ips)
	if len(results) != len(ips) {
		t.Fatalf("result length = %d, want %d", len(results), len(ips))
	}
	for i, ip := range ips {
		if want := d.Lookup(ip); results[i] != want {
			t.Errorf("result[%d] for %q = %+v, want %+v", i, ip, results[i], want)
		}
	}
	if !results[0].Found || results[0].Provider != ProviderAWS ||
		!results[2].Found || results[2].Provider != ProviderAzure ||
		results[1].Found || results[3].Found ||
		results[0] != results[4] || results[0] != results[5] {
		t.Fatalf("unexpected batch results: %+v", results)
	}
}

func TestLookupBatchAddrOrderAndMisses(t *testing.T) {
	d := &Detector{}
	d.state.Store(batchTestState(t, "aws"))
	addrs := []netip.Addr{
		netip.MustParseAddr("192.0.2.5"),
		{}, // zero Addr is invalid
		netip.MustParseAddr("2001:db8::1"),
		netip.MustParseAddr("203.0.113.5"),
		netip.MustParseAddr("192.0.2.5"),
		netip.MustParseAddr("::ffff:192.0.2.5"),
	}
	results := d.LookupBatchAddr(addrs)
	if len(results) != len(addrs) {
		t.Fatalf("result length = %d, want %d", len(results), len(addrs))
	}
	for i, addr := range addrs {
		if want := d.LookupAddr(addr); results[i] != want {
			t.Errorf("result[%d] for %v = %+v, want %+v", i, addr, results[i], want)
		}
	}
	if !results[0].Found || results[0].Provider != ProviderAWS ||
		!results[2].Found || results[2].Provider != ProviderAzure ||
		results[1].Found || results[3].Found ||
		results[0] != results[4] || results[0] != results[5] {
		t.Fatalf("unexpected batch results: %+v", results)
	}
}

func TestLookupBatchEmptyAndUninitialized(t *testing.T) {
	d := &Detector{}
	if got := d.LookupBatch(nil); got != nil {
		t.Fatalf("nil input = %v, want nil", got)
	}
	if got := d.LookupBatch([]string{}); got == nil || len(got) != 0 {
		t.Fatalf("empty input = %v, want non-nil empty slice", got)
	}
	if got := d.LookupBatchAddr(nil); got != nil {
		t.Fatalf("nil addr input = %v, want nil", got)
	}
	if got := d.LookupBatchAddr([]netip.Addr{}); got == nil || len(got) != 0 {
		t.Fatalf("empty addr input = %v, want non-nil empty slice", got)
	}
	results := d.LookupBatch([]string{"192.0.2.5", "invalid"})
	if len(results) != 2 || results[0].Found || results[1].Found {
		t.Fatalf("uninitialized detector results = %+v", results)
	}
	results = d.LookupBatchAddr([]netip.Addr{netip.MustParseAddr("192.0.2.5"), {}})
	if len(results) != 2 || results[0].Found || results[1].Found {
		t.Fatalf("uninitialized detector addr results = %+v", results)
	}
}

func TestLookupBatchConsistentSnapshotDuringUpdates(t *testing.T) {
	one, two := batchTestState(t, "aws"), batchTestState(t, "gcp")
	ips := slices.Repeat([]string{"192.0.2.5"}, 4096)
	addrs := slices.Repeat([]netip.Addr{netip.MustParseAddr("192.0.2.5")}, 4096)

	t.Run("string", func(t *testing.T) {
		checkSnapshotDuringSwaps(t, one, two, func(d *Detector) []LookupResult { return d.LookupBatch(ips) })
	})
	t.Run("addr", func(t *testing.T) {
		checkSnapshotDuringSwaps(t, one, two, func(d *Detector) []LookupResult { return d.LookupBatchAddr(addrs) })
	})
}

// checkSnapshotDuringSwaps keeps swapping states for the whole read phase and
// requires enough batches that provably had a swap inside them, so a per-item
// state load cannot pass by luck of scheduling (including GOMAXPROCS=1).
func checkSnapshotDuringSwaps(t *testing.T, one, two *detectorState, batch func(*Detector) []LookupResult) {
	d := &Detector{}
	d.state.Store(one)

	var swaps atomic.Uint64
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			// Count before storing: two count changes inside a batch window
			// prove at least one Store landed inside it.
			swaps.Add(1)
			if i%2 == 0 {
				d.state.Store(two)
			} else {
				d.state.Store(one)
			}
		}
	}()
	defer func() { close(stop); <-done }()

	const wantOverlaps = 20
	deadline := time.Now().Add(10 * time.Second)
	for overlaps, n := 0, 0; overlaps < wantOverlaps; n++ {
		if time.Now().After(deadline) {
			t.Fatalf("only %d of %d batches overlapped a state swap after %d batches", overlaps, wantOverlaps, n)
		}
		before := swaps.Load()
		results := batch(d)
		if swaps.Load()-before >= 2 {
			overlaps++
		}
		provider := results[0].Provider
		if provider != ProviderAWS && provider != ProviderGCP {
			t.Fatalf("batch provider %q", provider)
		}
		for j, result := range results {
			if !result.Found || result.Provider != provider {
				t.Fatalf("batch %d mixed snapshots at item %d: first %q, got %+v", n, j, provider, result)
			}
		}
	}
}

func TestPackageLevelLookupBatch(t *testing.T) {
	ips := []string{"52.94.76.1", "192.168.1.1", "invalid", "2600:1f18::1"}
	results := LookupBatch(ips)
	if len(results) != len(ips) {
		t.Fatalf("result length = %d, want %d", len(results), len(ips))
	}
	for i, ip := range ips {
		if want := Lookup(ip); results[i] != want {
			t.Errorf("LookupBatch[%d] for %q = %+v, want %+v", i, ip, results[i], want)
		}
	}

	addrs := []netip.Addr{netip.MustParseAddr("52.94.76.1"), netip.MustParseAddr("192.168.1.1"), {}}
	addrResults := LookupBatchAddr(addrs)
	if len(addrResults) != len(addrs) {
		t.Fatalf("addr result length = %d, want %d", len(addrResults), len(addrs))
	}
	for i, addr := range addrs {
		if want := LookupAddr(addr); addrResults[i] != want {
			t.Errorf("LookupBatchAddr[%d] for %v = %+v, want %+v", i, addr, addrResults[i], want)
		}
	}
}
