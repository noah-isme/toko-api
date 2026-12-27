package shipping

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

type countingClient struct {
	inner Client
	calls int
	last  RateReq
	err   error
	rates []Rate
}

func (c *countingClient) Rates(ctx context.Context, r RateReq) ([]Rate, error) {
	c.calls++
	c.last = r
	if c.err != nil {
		return nil, c.err
	}
	if c.rates != nil {
		return c.rates, nil
	}
	return c.inner.Rates(ctx, r)
}

func newCachedQuoter(t *testing.T) (*Quoter, *countingClient, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	// No retries, so the Redis-down test fails fast.
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1, DialTimeout: 200 * time.Millisecond})
	t.Cleanup(func() { _ = rdb.Close() })
	client := &countingClient{inner: MockClient{}}
	return &Quoter{
		Client:            client,
		Origin:            "KOTA_KEDIRI",
		DefaultWeightGram: 1000,
		Couriers:          []string{"jne"},
		Cache:             rdb,
		CacheTTL:          15 * time.Minute,
	}, client, mr
}

func TestQuoterCacheHitAvoidsSecondClientCall(t *testing.T) {
	q, client, _ := newCachedQuoter(t)
	ctx := context.Background()
	first, err := q.Rates(ctx, "tenant-a", "Jakarta", "jne")
	if err != nil {
		t.Fatalf("first Rates: %v", err)
	}
	second, err := q.Rates(ctx, "tenant-a", "Jakarta", "jne")
	if err != nil {
		t.Fatalf("second Rates: %v", err)
	}
	if client.calls != 1 {
		t.Fatalf("client calls = %d, want 1", client.calls)
	}
	if len(first) != len(second) || first[0] != second[0] {
		t.Fatalf("cached rates differ: %+v vs %+v", first, second)
	}
	// A different tenant has its own entry.
	if _, err := q.Rates(ctx, "tenant-b", "Jakarta", "jne"); err != nil {
		t.Fatalf("tenant-b Rates: %v", err)
	}
	if client.calls != 2 {
		t.Fatalf("client calls after other tenant = %d, want 2", client.calls)
	}
}

func TestQuoterRedisErrorFallsThroughToClient(t *testing.T) {
	q, client, mr := newCachedQuoter(t)
	mr.Close() // every Redis command now fails
	rates, err := q.Rates(context.Background(), "tenant-a", "Jakarta", "jne")
	if err != nil {
		t.Fatalf("Rates with Redis down: %v", err)
	}
	if client.calls != 1 || len(rates) != 2 {
		t.Fatalf("calls = %d, rates = %+v; want 1 live call and 2 rates", client.calls, rates)
	}
	if _, err := q.Rates(context.Background(), "tenant-a", "Jakarta", "jne"); err != nil {
		t.Fatalf("second Rates with Redis down: %v", err)
	}
	if client.calls != 2 {
		t.Fatalf("calls = %d, want 2 (no cache while Redis is down)", client.calls)
	}
}

func TestQuoterDestinationCaseAndSpacesShareOneEntry(t *testing.T) {
	q, client, _ := newCachedQuoter(t)
	ctx := context.Background()
	if _, err := q.Rates(ctx, "t", "Jakarta Selatan", "jne"); err != nil {
		t.Fatalf("Rates: %v", err)
	}
	if client.last.Destination != "Jakarta Selatan" {
		t.Fatalf("provider destination = %q, want trimmed original", client.last.Destination)
	}
	if _, err := q.Rates(ctx, "t", "  jakarta selatan ", "JNE"); err != nil {
		t.Fatalf("Rates: %v", err)
	}
	if client.calls != 1 {
		t.Fatalf("client calls = %d, want 1", client.calls)
	}
}

func TestQuoterSendsTrimmedDestinationAndServerWeight(t *testing.T) {
	client := &countingClient{inner: MockClient{}}
	q := &Quoter{Client: client, Origin: "ORIG", DefaultWeightGram: 1250, Couriers: []string{"jne"}}
	if _, err := q.Rates(context.Background(), "t", "  Bandung  ", "jne"); err != nil {
		t.Fatalf("Rates: %v", err)
	}
	want := RateReq{Origin: "ORIG", Destination: "Bandung", WeightGram: 1250, Courier: "jne"}
	if client.last != want {
		t.Fatalf("provider request = %+v, want %+v", client.last, want)
	}
}

func TestQuoterUnknownCourierAndServiceAreTyped(t *testing.T) {
	q := NewTestQuoter()
	ctx := context.Background()
	cases := []struct {
		name string
		call func() error
	}{
		{"rates unknown courier", func() error { _, err := q.Rates(ctx, "t", "Jakarta", "tiki"); return err }},
		{"rates empty courier", func() error { _, err := q.Rates(ctx, "t", "Jakarta", ""); return err }},
		{"resolve unknown courier", func() error { _, err := q.Resolve(ctx, "t", "Jakarta", "tiki-reg"); return err }},
		{"resolve unknown service", func() error { _, err := q.Resolve(ctx, "t", "Jakarta", "jne-oke"); return err }},
		{"resolve without courier prefix", func() error { _, err := q.Resolve(ctx, "t", "Jakarta", "jne"); return err }},
		{"resolve leading hyphen", func() error { _, err := q.Resolve(ctx, "t", "Jakarta", "-reg"); return err }},
		{"resolve trailing hyphen", func() error { _, err := q.Resolve(ctx, "t", "Jakarta", "jne-"); return err }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call()
			var invalid *InvalidServiceError
			if !errors.As(err, &invalid) {
				t.Fatalf("err = %v, want *InvalidServiceError", err)
			}
		})
	}
}

func TestQuoterResolveJneRegFromMockClient(t *testing.T) {
	q := NewTestQuoter()
	for _, id := range []string{"jne-reg", "JNE-REG", " jne-Reg "} {
		rate, err := q.Resolve(context.Background(), "t", "Jakarta", id)
		if err != nil {
			t.Fatalf("Resolve(%q): %v", id, err)
		}
		if rate.Service != "REG" || rate.Price != 15000 || rate.Courier != "jne" || rate.ETD != "2-3" {
			t.Fatalf("Resolve(%q) = %+v, want jne REG 15000 2-3", id, rate)
		}
	}
}

func TestQuoterResolveNormalisesMultiWordService(t *testing.T) {
	client := &countingClient{rates: []Rate{{Service: "Same Day", Price: 40000, ETD: "0"}}}
	q := &Quoter{Client: client, Couriers: []string{"jne"}}
	rate, err := q.Resolve(context.Background(), "t", "Jakarta", "jne-same-day")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if rate.Price != 40000 {
		t.Fatalf("rate = %+v", rate)
	}
}

func TestQuoterNeverReturnsNegativePrice(t *testing.T) {
	client := &countingClient{rates: []Rate{{Service: "REG", Price: -500, ETD: "1"}}}
	q := &Quoter{Client: client, Couriers: []string{"jne"}}
	rate, err := q.Resolve(context.Background(), "t", "Jakarta", "jne-reg")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if rate.Price != 0 {
		t.Fatalf("price = %d, want 0", rate.Price)
	}
}

func TestQuoterProviderErrorIsNotTyped(t *testing.T) {
	client := &countingClient{err: errors.New("provider down")}
	q := &Quoter{Client: client, Couriers: []string{"jne"}}
	_, err := q.Resolve(context.Background(), "t", "Jakarta", "jne-reg")
	if err == nil {
		t.Fatal("want error")
	}
	var invalid *InvalidServiceError
	if errors.As(err, &invalid) {
		t.Fatalf("provider error must not be an InvalidServiceError: %v", err)
	}
}

func TestQuoterMissingDestination(t *testing.T) {
	_, err := NewTestQuoter().Rates(context.Background(), "t", "   ", "jne")
	if !errors.Is(err, ErrMissingDestination) {
		t.Fatalf("err = %v, want ErrMissingDestination", err)
	}
}
