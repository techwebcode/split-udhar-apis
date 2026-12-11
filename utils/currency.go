package utils

import (
	"fmt"
	"strings"
)

var currencySymbols = map[string]string{
	"INR": "₹",
	"USD": "$",
	"EUR": "€",
	"GBP": "£",
	"AED": "AED ",
	"CAD": "CA$",
	"AUD": "A$",
	"SGD": "S$",
	"JPY": "¥",
	"CHF": "CHF ",
}

// CurrencySymbol returns the display symbol for an ISO 4217 currency code,
// defaulting to "₹" when blank or unrecognized.
func CurrencySymbol(code string) string {
	if sym, ok := currencySymbols[strings.ToUpper(strings.TrimSpace(code))]; ok {
		return sym
	}
	return "₹"
}

// FormatCurrencyAmount formats a rounded notification amount using the symbol
// for the given currency code.
func FormatCurrencyAmount(code string, amount float64) string {
	return fmt.Sprintf("%s%.0f", CurrencySymbol(code), amount)
}
