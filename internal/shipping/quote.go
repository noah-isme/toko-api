package shipping

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// DefaultQuoteWeightGram is the parcel weight used when no weight is
// configured. Products carry no weight yet, so every quote uses one
// server-side weight (SHIPPING_DEFAULT_WEIGHT_GRAM).
const DefaultQuoteWeightGram = 1000

// quoteCacheKeyPrefix namespaces cached quotes in Redis.
const quoteCacheKeyPrefix = "shipping:quote:v1"

// ErrMissingDestination is returned when a quote has no destination.
var ErrMissingDestination = errors.New("shipping destination is required")

// InvalidServiceError reports a courier or service the Quoter refuses to
// price: a courier outside the allow-list, a service the provider did not
// quote, or a shipping service id without a "<courier>-" prefix.
type InvalidServiceError struct {
	ServiceID string
	Courier   string
	Reason    string
}

func (e *InvalidServiceError) Error() string {
	switch {
	case e.ServiceID != "":
		return fmt.Sprintf("invalid shipping service %q: %s", e.ServiceID, e.Reason)
	case e.Courier != "":
		return fmt.Sprintf("invalid courier %q: %s", e.Courier, e.Reason)
	default:
		return "invalid shipping service: " + e.Reason
	}
}

// Quoter prices shipping on the server. The quote endpoint, the checkout
// draft and the checkout all use one Quoter, so they see the same rate: the
// destination comes from the caller (the address row at checkout), the
// courier must be allow-listed, and the weight is DefaultWeightGram. Cached
// rates keep the three calls on one provider response for CacheTTL.
type Quoter struct {
	Client            Client
	Origin            string
	DefaultWeightGram int
	// Couriers is the allow-list of courier codes (lower-case).
	Couriers []string
	// Cache is optional; nil disables caching. A Redis error falls through to
	// a live provider call.
	Cache    redis.Cmdable
	CacheTTL time.Duration
}

// NewTestQuoter returns a Quoter over MockClient (REG 15000, YES 30000) with
// no cache and the single courier "jne". It is meant for tests in other
// packages that build a checkout.Service.
func NewTestQuoter() *Quoter {
	return &Quoter{Client: MockClient{}, DefaultWeightGram: DefaultQuoteWeightGram, Couriers: []string{"jne"}}
}

// AllowsCourier reports whether courier (any case, surrounding spaces
// ignored) is in the allow-list.
func (q *Quoter) AllowsCourier(courier string) bool {
	c := strings.ToLower(strings.TrimSpace(courier))
	if c == "" {
		return false
	}
	for _, allowed := range q.Couriers {
		if strings.ToLower(strings.TrimSpace(allowed)) == c {
			return true
		}
	}
	return false
}

// Rates returns the rates of one allow-listed courier for a destination. The
// provider receives the trimmed destination; the cache key uses it trimmed
// and lower-cased. Prices are never negative.
func (q *Quoter) Rates(ctx context.Context, tenantID, destination, courier string) ([]Rate, error) {
	if q == nil || q.Client == nil {
		return nil, errors.New("shipping quoter not configured")
	}
	dest := strings.TrimSpace(destination)
	if dest == "" {
		return nil, ErrMissingDestination
	}
	c := strings.ToLower(strings.TrimSpace(courier))
	if !q.AllowsCourier(c) {
		return nil, &InvalidServiceError{Courier: c, Reason: "courier is not supported"}
	}
	weight := q.weight()
	key := q.cacheKey(tenantID, dest, c, weight)
	if rates, ok := q.cached(ctx, key); ok {
		return rates, nil
	}
	raw, err := q.Client.Rates(ctx, RateReq{Origin: q.Origin, Destination: dest, WeightGram: weight, Courier: c})
	if err != nil {
		return nil, fmt.Errorf("quote %s rates: %w", c, err)
	}
	rates := make([]Rate, 0, len(raw))
	for _, r := range raw {
		if r.Price < 0 {
			r.Price = 0
		}
		r.Courier = c
		rates = append(rates, r)
	}
	if len(rates) > 0 {
		q.store(ctx, key, rates)
	}
	return rates, nil
}

// Resolve prices one shipping service id of the form "<courier>-<service>",
// the id the storefront builds from a quote. The service part is matched
// after the storefront's normalisation (trim, lower-case, whitespace to "-").
func (q *Quoter) Resolve(ctx context.Context, tenantID, destination, shippingServiceID string) (Rate, error) {
	id := strings.TrimSpace(shippingServiceID)
	idx := strings.Index(id, "-")
	if idx <= 0 || idx == len(id)-1 {
		return Rate{}, &InvalidServiceError{ServiceID: shippingServiceID, Reason: `expected "<courier>-<service>"`}
	}
	courier := strings.ToLower(strings.TrimSpace(id[:idx]))
	service := NormaliseServiceCode(id[idx+1:])
	if service == "" {
		return Rate{}, &InvalidServiceError{ServiceID: shippingServiceID, Reason: `expected "<courier>-<service>"`}
	}
	if !q.AllowsCourier(courier) {
		return Rate{}, &InvalidServiceError{ServiceID: shippingServiceID, Courier: courier, Reason: "courier is not supported"}
	}
	rates, err := q.Rates(ctx, tenantID, destination, courier)
	if err != nil {
		return Rate{}, err
	}
	for _, r := range rates {
		if NormaliseServiceCode(r.Service) == service {
			return r, nil
		}
	}
	return Rate{}, &InvalidServiceError{ServiceID: shippingServiceID, Courier: courier, Reason: "service is not offered for this destination"}
}

var whitespaceRun = regexp.MustCompile(`\s+`)

// NormaliseServiceCode mirrors the storefront's service code: trimmed,
// lower-cased, every whitespace run replaced by "-".
func NormaliseServiceCode(service string) string {
	return whitespaceRun.ReplaceAllString(strings.ToLower(strings.TrimSpace(service)), "-")
}

func (q *Quoter) weight() int {
	if q.DefaultWeightGram > 0 {
		return q.DefaultWeightGram
	}
	return DefaultQuoteWeightGram
}

func (q *Quoter) cacheKey(tenantID, dest, courier string, weight int) string {
	return fmt.Sprintf("%s:%s:%s:%s:%d:%s", quoteCacheKeyPrefix, tenantID, strings.ToLower(strings.TrimSpace(q.Origin)), courier, weight, strings.ToLower(dest))
}

func (q *Quoter) cached(ctx context.Context, key string) ([]Rate, bool) {
	if q.Cache == nil || q.CacheTTL <= 0 {
		return nil, false
	}
	raw, err := q.Cache.Get(ctx, key).Bytes()
	if err != nil {
		return nil, false
	}
	var rates []Rate
	if err := json.Unmarshal(raw, &rates); err != nil || len(rates) == 0 {
		return nil, false
	}
	return rates, true
}

func (q *Quoter) store(ctx context.Context, key string, rates []Rate) {
	if q.Cache == nil || q.CacheTTL <= 0 {
		return
	}
	raw, err := json.Marshal(rates)
	if err != nil {
		return
	}
	_ = q.Cache.Set(ctx, key, raw, q.CacheTTL).Err()
}
