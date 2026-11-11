//go:build integration

package shipping_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
	"github.com/noah-isme/backend-toko/internal/shipping"
	"github.com/noah-isme/backend-toko/internal/tenant"
)

// Run: DATABASE_URL=... go test -tags integration ./internal/shipping -run 'Status|Cancel'

func shippingTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close) // registered first, so it runs after the data cleanup
	return pool
}

// newShippingTenantOrder inserts a fresh tenant with one PAID order and
// removes both (shipments cascade with the order) when the test ends.
func newShippingTenantOrder(t *testing.T, pool *pgxpool.Pool) (tenantID, orderID uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	tenantID, orderID = uuid.New(), uuid.New()
	suffix := uuid.NewString()[:8]
	if _, err := pool.Exec(ctx, `INSERT INTO tenants (id, slug, name) VALUES ($1, $2, $3)`,
		tenantID, "it-shipping-"+suffix, "shipping integration "+suffix); err != nil {
		t.Fatalf("insert tenant: %v", err)
	}
	t.Cleanup(func() {
		for _, stmt := range []string{`DELETE FROM orders WHERE tenant_id = $1`, `DELETE FROM tenants WHERE id = $1`} {
			if _, err := pool.Exec(context.Background(), stmt, tenantID); err != nil {
				t.Errorf("cleanup %q: %v", stmt, err)
			}
		}
	})
	if _, err := pool.Exec(ctx, `INSERT INTO orders (id, status, pricing_subtotal, pricing_total, tenant_id) VALUES ($1, 'PAID', 1000, 1000, $2)`,
		orderID, tenantID); err != nil {
		t.Fatalf("insert order: %v", err)
	}
	return tenantID, orderID
}

// newShippingService builds the service the way cmd/api/main.go does with
// SHIPPING_PROVIDER=rajaongkir-mock (no mailer, no event bus).
func newShippingService(pool *pgxpool.Pool) *shipping.Service {
	return &shipping.Service{Q: dbgen.New(pool), Provider: shipping.RajaOngkirMock{}}
}

// TestShipmentCreateStatusIntegration: creating a shipment for a PAID order
// stores the order's tenant on the shipment and moves the order to PACKED.
// Before the fix the INSERT failed with 23502 (CreateShipment omitted the NOT
// NULL tenant_id) and, once that was fixed, the status update with 42804.
func TestShipmentCreateStatusIntegration(t *testing.T) {
	pool := shippingTestPool(t)
	tenantID, orderID := newShippingTenantOrder(t, pool)
	ctx := tenant.WithTenant(context.Background(), tenantID.String())

	if _, err := newShippingService(pool).Create(ctx, toPGUUID(tenantID), toPGUUID(orderID), "jne", "TRACK-IT"); err != nil {
		t.Fatalf("Create: %v", err)
	}
	var shipmentTenant uuid.UUID
	var orderStatus string
	if err := pool.QueryRow(context.Background(), `SELECT
		(SELECT tenant_id FROM shipments WHERE order_id = $1),
		(SELECT status::text FROM orders WHERE id = $1)`, orderID).Scan(&shipmentTenant, &orderStatus); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if shipmentTenant != tenantID {
		t.Errorf("shipment tenant_id = %s, want %s", shipmentTenant, tenantID)
	}
	if orderStatus != "PACKED" {
		t.Errorf("order status = %s, want PACKED", orderStatus)
	}
}

// TestAdminCreateShipmentCrossTenantStatus: an admin of another tenant gets
// 404 and no shipment row is written.
func TestAdminCreateShipmentCrossTenantStatus(t *testing.T) {
	pool := shippingTestPool(t)
	_, orderID := newShippingTenantOrder(t, pool)
	intruder, _ := newShippingTenantOrder(t, pool)

	h := &shipping.Handler{Svc: newShippingService(pool), Q: dbgen.New(pool)}
	r := chi.NewRouter()
	r.Post("/orders/{id}/shipment", h.AdminCreate)
	req := httptest.NewRequest(http.MethodPost, "/orders/"+orderID.String()+"/shipment", strings.NewReader(`{"courier":"jne","trackingNumber":"X"}`))
	req = req.WithContext(tenant.WithTenant(req.Context(), intruder.String()))
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("status code = %d, want 404; body %s", rr.Code, rr.Body.String())
	}
	var shipments int
	var orderStatus string
	if err := pool.QueryRow(context.Background(), `SELECT
		(SELECT count(*) FROM shipments WHERE order_id = $1)::int,
		(SELECT status::text FROM orders WHERE id = $1)`, orderID).Scan(&shipments, &orderStatus); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if shipments != 0 || orderStatus != "PAID" {
		t.Fatalf("cross-tenant request wrote: %d shipments, order %s; want 0, PAID", shipments, orderStatus)
	}
}
