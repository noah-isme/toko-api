package payment

import (
	"fmt"
	"net/http"

	"github.com/noah-isme/backend-toko/internal/common"
	dbgen "github.com/noah-isme/backend-toko/internal/db/gen"
)

// Error codes returned by CreateIntent when an order cannot take a payment.
const (
	// CodeReservationExpired: the order expired (the checkout-expiry job or
	// a provider-reported expiry released its stock); the customer must
	// order again.
	CodeReservationExpired = "RESERVATION_EXPIRED"
	// CodeOrderNotPayable: the order is paid, cancelled or otherwise not
	// PENDING_PAYMENT.
	CodeOrderNotPayable = "ORDER_NOT_PAYABLE"
)

// errNotPayable is the 409 CreateIntent returns for an order that is not
// PENDING_PAYMENT. It wraps ErrOrderNotPayable, so errors.Is still matches.
// An EXPIRED order reports RESERVATION_EXPIRED: its stock was released when
// it expired.
func errNotPayable(status dbgen.OrderStatus) *common.AppError {
	switch status {
	case dbgen.OrderStatusEXPIRED:
		return common.NewAppError(CodeReservationExpired, "stok untuk pesanan ini sudah tidak dipesan; silakan pesan ulang", http.StatusConflict, ErrOrderNotPayable)
	case dbgen.OrderStatusPAID:
		return common.NewAppError(CodeOrderNotPayable, "pesanan ini sudah dibayar", http.StatusConflict, ErrOrderNotPayable)
	default:
		return common.NewAppError(CodeOrderNotPayable, fmt.Sprintf("order status %s does not allow payment", status), http.StatusConflict, ErrOrderNotPayable)
	}
}
