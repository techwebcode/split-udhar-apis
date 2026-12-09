package utils

import "strings"

// NormalizeMobile reduces a phone number to its last 10 digits, stripping country
// codes, spaces and punctuation. Numbers reach the API in a mix of formats
// ("+91 98765 43210", "09876543210", "9876543210"), so comparisons and map keys
// must go through this to avoid treating one contact as several.
func NormalizeMobile(mobile string) string {
	digits := make([]rune, 0, len(mobile))
	for _, ch := range mobile {
		if ch >= '0' && ch <= '9' {
			digits = append(digits, ch)
		}
	}
	if len(digits) >= 10 {
		return string(digits[len(digits)-10:])
	}
	return string(digits)
}

// MobileLookupVariants returns deduplicated exact mobile representations for
// index-backed SQL `IN (...)` queries, avoiding unindexed `LIKE '%...'` or
// `RIGHT(...)` full table scans.
func MobileLookupVariants(mobile string) []string {
	trimmed := strings.TrimSpace(mobile)
	if trimmed == "" {
		return nil
	}

	seen := make(map[string]struct{}, 5)
	variants := make([]string, 0, 5)
	add := func(v string) {
		if v == "" {
			return
		}
		if _, ok := seen[v]; !ok {
			seen[v] = struct{}{}
			variants = append(variants, v)
		}
	}

	add(trimmed)
	clean := NormalizeMobile(trimmed)
	if clean != "" {
		add(clean)
		if len(clean) == 10 {
			add("+91" + clean)
			add("91" + clean)
			add("0" + clean)
		}
	}
	return variants
}

// SameMobile reports whether two numbers refer to the same subscriber once
// normalized. A blank or digitless number identifies nobody, so it never
// matches — otherwise unrelated contacts would collapse into a single entry.
func SameMobile(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	na, nb := NormalizeMobile(a), NormalizeMobile(b)
	return na != "" && na == nb
}
