package client

import (
	"slices"
	"sync"
	"testing"
)

func TestDomainPoolNormalizesAndDeduplicates(t *testing.T) {
	messy := []string{
		"", "   ", "////",
		" https://a.example.test/ ", "https://a.example.test",
		"https://b.example.test///",
		"HTTPS://A.Example.test:443/", "https://b.example.test:443",
		"https://A.example.test/Path/",
		"http://c.example.test:80", "http://C.example.test", "http://c.example.test:443",
		" not-a-url/ ",
	}
	want := []string{"https://a.example.test", "https://b.example.test", "https://a.example.test/Path", "http://c.example.test", "http://c.example.test:443", "not-a-url"}

	merged := NewDomainPool(nil)
	merged.Merge(messy)
	for name, pool := range map[string]*DomainPool{"new": NewDomainPool(messy), "merge": merged} {
		if got := pool.Snapshot(); !slices.Equal(got, want) {
			t.Errorf("%s: snapshot = %q, want %q", name, got, want)
		}
	}

	pool := NewDomainPool(want)
	pool.Promote(" https://b.example.test/ ")
	if got, want := pool.Snapshot(), []string{"https://b.example.test", "https://a.example.test", "https://a.example.test/Path", "http://c.example.test", "http://c.example.test:443", "not-a-url"}; !slices.Equal(got, want) {
		t.Errorf("after promoting: snapshot = %q, want %q", got, want)
	}
	pool.Demote("https://b.example.test/")
	if got, want := pool.Snapshot(), []string{"https://a.example.test", "https://a.example.test/Path", "http://c.example.test", "http://c.example.test:443", "not-a-url", "https://b.example.test"}; !slices.Equal(got, want) {
		t.Errorf("after demoting: snapshot = %q, want %q", got, want)
	}
}

func TestDomainPoolOperations(t *testing.T) {
	promote := func(baseURL string) func(*DomainPool) { return func(p *DomainPool) { p.Promote(baseURL) } }
	confirm := func(baseURL string) func(*DomainPool) { return func(p *DomainPool) { p.Confirm(baseURL) } }
	demote := func(baseURL string) func(*DomainPool) { return func(p *DomainPool) { p.Demote(baseURL) } }
	merge := func(baseURLs ...string) func(*DomainPool) { return func(p *DomainPool) { p.Merge(baseURLs) } }
	type steps []func(*DomainPool)

	for _, tc := range []struct {
		name    string
		initial []string
		steps   steps
		want    []string
	}{
		{"promote moves to the front", []string{"a", "b", "c", "d"}, steps{promote("c")}, []string{"c", "a", "b", "d"}},
		{"promote keeps the first", []string{"a", "b"}, steps{promote("a")}, []string{"a", "b"}},
		{"promote ignores unknown domains", []string{"a", "b"}, steps{promote("x"), promote("")}, []string{"a", "b"}},
		{"confirm moves to the front", []string{"a", "b", "c"}, steps{confirm("b")}, []string{"b", "a", "c"}},
		{"demote moves to the back", []string{"a", "b", "c", "d"}, steps{demote("b")}, []string{"a", "c", "d", "b"}},
		{"demote keeps the last", []string{"a", "b"}, steps{demote("b")}, []string{"a", "b"}},
		{"demote ignores unknown domains", []string{"a", "b"}, steps{demote("x")}, []string{"a", "b"}},
		{"merge appends new domains and keeps the order", []string{"b", "a"}, steps{merge("a", "c", "b", "d")}, []string{"b", "a", "c", "d"}},
		{"merge removes withdrawn domains", []string{"a", "b", "c"}, steps{merge("c", "b")}, []string{"b", "c"}},
		{"merge keeps the confirmed domain wherever it is", []string{"a", "b"}, steps{confirm("a"), demote("a"), merge("c")}, []string{"a", "c"}},
		{"merge keeps only the last confirmed domain", []string{"a", "b"}, steps{confirm("a"), confirm("b"), merge("c")}, []string{"b", "c"}},
		{"promoted domains are not confirmed", []string{"a", "b"}, steps{confirm("a"), promote("b"), merge("c")}, []string{"a", "c"}},
		{"confirming an unknown domain changes nothing", []string{"a", "b"}, steps{confirm("a"), confirm("x"), merge("c")}, []string{"a", "c"}},
		{"merge into an empty pool", nil, steps{merge("b", "a")}, []string{"b", "a"}},
		{"reordering an empty pool", nil, steps{promote("a"), confirm("a"), demote("a")}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := NewDomainPool(tc.initial)
			for _, step := range tc.steps {
				step(pool)
			}
			if got := pool.Snapshot(); !slices.Equal(got, tc.want) {
				t.Fatalf("snapshot = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDomainPoolDoesNotShareSlicesWithCallers(t *testing.T) {
	input := []string{"a", "b"}
	pool := NewDomainPool(input)
	input[0] = "changed"
	snapshot := pool.Snapshot()
	pool.Demote("a")
	if want := []string{"a", "b"}; !slices.Equal(snapshot, want) {
		t.Fatalf("earlier snapshot = %q, want %q", snapshot, want)
	}
	snapshot[0] = "changed"
	if got, want := pool.Snapshot(), []string{"b", "a"}; !slices.Equal(got, want) {
		t.Fatalf("snapshot = %q, want %q", got, want)
	}
}

func TestDomainPoolConcurrentReorderingKeepsEveryDomain(t *testing.T) {
	domains := []string{"a", "b", "c", "d"}
	pool := NewDomainPool(domains)
	var workers sync.WaitGroup
	for _, domain := range domains {
		workers.Go(func() {
			for range 200 {
				pool.Promote(domain)
				pool.Merge(domains)
				pool.Confirm(domain)
				pool.Demote(domain)
				if got := pool.Snapshot(); len(got) != len(domains) {
					t.Errorf("snapshot = %q, want %d domains", got, len(domains))
					return
				}
			}
		})
	}
	workers.Wait()

	got := pool.Snapshot()
	slices.Sort(got)
	if !slices.Equal(got, domains) {
		t.Fatalf("domains = %q, want %q", got, domains)
	}
}
