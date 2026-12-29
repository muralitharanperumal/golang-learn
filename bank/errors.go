package bank

import (
	"errors"
	"fmt"
)

// Sentinel errors: declared once, checked with errors.Is.
var (
	ErrInvalidAmount     = errors.New("invalid amount")
	ErrInsufficientFunds = errors.New("insufficient funds")
	ErrWithdrawalLimit   = errors.New("withdrawal limit exceeded")
	ErrOverdraftLimit    = errors.New("overdraft limit exceeded")
	ErrAccountFrozen     = errors.New("account frozen")
	ErrAccountExists     = errors.New("account already exists")
	ErrAccountNotFound   = errors.New("account not found")
	ErrInvalidData       = errors.New("invalid input data")
	ErrSameAccount       = errors.New("cannot transfer to the same account")
	// ErrBusy: the request could not get its locks in time (a lock timeout,
	// or deadlocks that kept happening). Nothing was changed, so the
	// client may safely try again a little later.
	ErrBusy = errors.New("busy, try again shortly")
)

// InsufficientFundsError carries the amounts, for callers that want them
// (errors.As). Unwrap keeps errors.Is(err, ErrInsufficientFunds) working.
type InsufficientFundsError struct {
	Needed    int64
	Available int64
}

func (e *InsufficientFundsError) Error() string {
	return fmt.Sprintf("insufficient funds: needed %s, available %s",
		FormatCents(e.Needed), FormatCents(e.Available))
}

// Unwrap says "inside me is ErrInsufficientFunds". errors.Is follows
// Unwrap step by step, so errors.Is(err, ErrInsufficientFunds) still
// finds the sentinel even though we return this custom type.
func (e *InsufficientFundsError) Unwrap() error {
	return ErrInsufficientFunds
}

// FormatCents turns cents into "123.45", keeping the minus sign for negatives.
// Integer division truncates toward zero, so -150/100 is -1 and -150%100 is -50.
// We take the sign first, then format the absolute value.
func FormatCents(cents int64) string {
	sign := ""
	if cents < 0 {
		sign = "-"
		cents = -cents
	}
	return fmt.Sprintf("%s%d.%02d", sign, cents/100, cents%100)
}
