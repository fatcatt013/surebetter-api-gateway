package accounts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/surebetter/api-gateway/internal/fapi"
)

// PaymentsConfig is the payment provider's setup (cmd/gateway payments_config.go, from env).
type PaymentsConfig struct {
	Provider        string // off, fake, fapi
	FormURL         string // where browsers load FAPI's form script and order pages (https://form.fapi.cz; the fake's URL)
	CheckoutFieldID int64  // the FAPI custom field that carries our checkout token
	TestMode        bool   // FAPI test account (shown on the Settings card)
	RetryByDate     bool   // FAPI confirmed that a new automatic_charge_date schedules a retry (Decision 12)
	WebhookSecret   string // ?token= of the FAPI receivers
}

// billingProvider is what billing needs from FAPI; *fapi.Client satisfies it (the fake FAPI answers the same calls).
type billingProvider interface {
	Invoice(ctx context.Context, id int64) (fapi.Invoice, error)
	InvoicePDF(ctx context.Context, id int64) ([]byte, error)
	ListInvoices(ctx context.Context, q fapi.InvoiceQuery) ([]fapi.Invoice, error)
	CreateInvoice(ctx context.Context, in fapi.NewInvoice) (fapi.Invoice, error)
	CreateCreditNote(ctx context.Context, in fapi.NewCreditNote) (fapi.Invoice, error)
	CancelInvoice(ctx context.Context, id int64, reason string) error
	SetChargeDate(ctx context.Context, id int64, day string) error
	PeriodicInvoice(ctx context.Context, id int64) (fapi.PeriodicInvoice, error)
	SetPeriodicStatus(ctx context.Context, id int64, status string) (fapi.PeriodicInvoice, error)
	SetPeriodicPeriod(ctx context.Context, id int64, period string) error
	UpdateItem(ctx context.Context, id int64, name string, price int64, code string) error
	CreateNextInvoice(ctx context.Context, id int64) (fapi.Invoice, error)
	DeleteItem(ctx context.Context, id int64) error
	PaymentsForInvoice(ctx context.Context, id int64, number string) ([]fapi.Payment, error)
	Refund(ctx context.Context, id, amount int64, reason string) (fapi.Payment, error)
	CreateDiscountCode(ctx context.Context, in fapi.NewDiscountCode) (fapi.DiscountCode, error)
	DeleteDiscountCode(ctx context.Context, id int64) error
	OrderByPath(ctx context.Context, path string) (fapi.Order, error)
}

var _ billingProvider = (*fapi.Client)(nil)

// payments is the configured provider (nil on the Service = off).
type payments struct {
	cfg  PaymentsConfig
	fapi billingProvider
}

// SetPayments turns payments on (provider fake or fapi with a client) or off.
func (s *Service) SetPayments(cfg PaymentsConfig, p billingProvider) {
	defer s.clearPublicPlans()
	if (cfg.Provider != "fake" && cfg.Provider != "fapi") || p == nil {
		s.pay = nil
		return
	}
	s.pay = &payments{cfg: cfg, fapi: p}
}

// paymentsMode is "off" (no provider), "paused" (Settings › Disconnect) or "on".
func (s *Service) paymentsMode(q querier) (string, error) {
	if s.pay == nil {
		return "off", nil
	}
	var v sql.NullString
	if err := q.QueryRow(`SELECT value FROM settings WHERE key = 'payments_paused'`).Scan(&v); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if v.String == "true" {
		return "paused", nil
	}
	return "on", nil
}

// requirePayments refuses a billing call while payments are off; sale = a new purchase or upgrade, also refused while
// paused (money events, cancels, withdrawals and refunds are not sales).
func (s *Service) requirePayments(sale bool) error {
	mode, err := s.paymentsMode(s.db)
	switch {
	case err != nil:
		return err
	case mode == "off":
		return ErrPaymentsOff
	case mode == "paused" && sale:
		return ErrPaymentsPaused
	}
	return nil
}

// fapiCtx bounds one FAPI call.
func fapiCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 20*time.Second)
}

// providerErr wraps a FAPI failure as ErrProvider (502 provider_error).
func providerErr(op string, err error) error { return fmt.Errorf("%w: %s: %v", ErrProvider, op, err) }
