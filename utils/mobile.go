package utils

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/nyaruka/phonenumbers"
)

// DefaultPhoneRegion is the fallback ISO-3166-1 alpha-2 region assumed when a
// caller supplies a national number without an explicit country calling code.
const DefaultPhoneRegion = "IN"

var e164Pattern = regexp.MustCompile(`^\+[1-9]\d{6,14}$`)

// ResolvePhoneRegion converts an ISO-3166-1 alpha-2 region ("IN", "US", "GB")
// or calling code ("+91", "1", "+44") into a canonical uppercase ISO region
// code for libphonenumber. Falls back to DefaultPhoneRegion ("IN").
func ResolvePhoneRegion(hint string) string {
	trimmed := strings.ToUpper(strings.TrimSpace(hint))
	if trimmed == "" {
		return DefaultPhoneRegion
	}

	if len(trimmed) == 2 && trimmed[0] >= 'A' && trimmed[0] <= 'Z' && trimmed[1] >= 'A' && trimmed[1] <= 'Z' {
		if len(phonenumbers.GetSupportedCallingCodes()) > 0 {
			if cc := phonenumbers.GetCountryCodeForRegion(trimmed); cc > 0 {
				return trimmed
			}
		}
		return trimmed
	}

	digits := strings.TrimPrefix(trimmed, "+")
	if cc, err := strconv.Atoi(digits); err == nil && cc > 0 {
		if region := phonenumbers.GetRegionCodeForCountryCode(cc); region != "" && region != "ZZ" {
			return region
		}
	}

	return DefaultPhoneRegion
}

// cleanRawPhoneInput preserves a leading '+' and strips whitespace/formatting
// characters while keeping ASCII digits. Rejects clearly non-phone strings
// (e.g., emails) early.
func cleanRawPhoneInput(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("phone number is required")
	}
	if strings.Contains(trimmed, "@") {
		return "", errors.New("invalid phone number")
	}

	var b strings.Builder
	b.Grow(len(trimmed))
	hasPlus := false
	hasInvalidAlpha := false

	for i, r := range trimmed {
		switch {
		case r == '+' && b.Len() == 0:
			hasPlus = true
			b.WriteRune('+')
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '(' || r == ')' || r == '.':
			// Formatting punctuation is ignored.
		case r == '+' && i > 0:
			hasInvalidAlpha = true
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
			hasInvalidAlpha = true
		}
	}

	cleaned := b.String()
	digits := strings.TrimPrefix(cleaned, "+")
	if hasInvalidAlpha || digits == "" {
		return "", errors.New("invalid phone number format")
	}
	if !hasPlus && strings.HasPrefix(digits, "00") && len(digits) > 9 {
		cleaned = "+" + digits[2:]
	}
	return cleaned, nil
}

// NormalizeToE164 validates raw against defaultRegion (default "IN") and
// returns canonical E.164 ("+<country_code><subscriber_number>"), e.g.
// "+919876543210", "+14155550199", "+447700900123".
func NormalizeToE164(raw string, regionHint ...string) (string, error) {
	cleaned, err := cleanRawPhoneInput(raw)
	if err != nil {
		return "", err
	}

	hint := DefaultPhoneRegion
	if len(regionHint) > 0 && strings.TrimSpace(regionHint[0]) != "" {
		hint = regionHint[0]
	}
	region := ResolvePhoneRegion(hint)

	digits := strings.TrimPrefix(cleaned, "+")
	if len(digits) < 7 || len(digits) > 15 {
		return "", errors.New("phone number must contain between 7 and 15 digits")
	}

	var parsed *phonenumbers.PhoneNumber
	if strings.HasPrefix(cleaned, "+") {
		parsed, err = phonenumbers.Parse(cleaned, "")
	} else {
		// Legacy local clients sometimes send 12 digits ("919876543210") for India
		// or 11 digits ("14155550199") for NANP without the leading '+'.
		if region == "IN" && len(digits) == 12 && strings.HasPrefix(digits, "91") {
			if candidate, pErr := phonenumbers.Parse("+"+digits, ""); pErr == nil && phonenumbers.IsPossibleNumber(candidate) {
				parsed = candidate
			}
		} else if (region == "US" || region == "CA") && len(digits) == 11 && strings.HasPrefix(digits, "1") {
			if candidate, pErr := phonenumbers.Parse("+"+digits, ""); pErr == nil && phonenumbers.IsPossibleNumber(candidate) {
				parsed = candidate
			}
		}
		if parsed == nil {
			parsed, err = phonenumbers.Parse(cleaned, region)
		}
	}
	if err != nil || parsed == nil {
		return "", fmt.Errorf("invalid phone number: %v", err)
	}

	// Handle numbers typed without '+' where national trunk '0' was omitted or
	// region calling code was included on international input.
	if !phonenumbers.IsPossibleNumber(parsed) && !strings.HasPrefix(cleaned, "+") {
		if intl, iErr := phonenumbers.Parse("+"+digits, ""); iErr == nil && phonenumbers.IsPossibleNumber(intl) {
			parsed = intl
		}
	}

	if !phonenumbers.IsPossibleNumber(parsed) {
		return "", errors.New("phone number length is invalid for the selected country")
	}

	e164 := phonenumbers.Format(parsed, phonenumbers.E164)
	if !e164Pattern.MatchString(e164) {
		return "", errors.New("phone number cannot be formatted to canonical E.164")
	}

	return e164, nil
}

// IsValidE164 verifies that s is already in canonical E.164 format and passes
// libphonenumber possibility checks without mutating it.
func IsValidE164(s string) bool {
	if !e164Pattern.MatchString(s) {
		return false
	}
	parsed, err := phonenumbers.Parse(s, "")
	if err != nil || parsed == nil {
		return false
	}
	return phonenumbers.IsPossibleNumber(parsed)
}

// NormalizeMobile normalizes a phone number into canonical E.164 when valid
// (defaulting bare 10-digit Indian numbers to "+91..."). For sub-7-digit
// internal strings it returns trimmed digits so defensive callers never panic.
func NormalizeMobile(mobile string, regionHint ...string) string {
	trimmed := strings.TrimSpace(mobile)
	if trimmed == "" || strings.Contains(trimmed, "@") {
		return ""
	}
	if e164, err := NormalizeToE164(trimmed, regionHint...); err == nil {
		return e164
	}

	// Best-effort fallback for already-short numeric tokens (e.g. "12345" in unit tests).
	var b strings.Builder
	for _, r := range trimmed {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		} else if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			return ""
		}
	}
	return b.String()
}

// MobileLookupVariants returns the canonical E.164 representation as a
// single-element slice for indexed SQL equality/IN queries after E.164 migration.
func MobileLookupVariants(mobile string) []string {
	norm := NormalizeMobile(mobile)
	if norm == "" {
		return nil
	}
	return []string{norm}
}

// SameMobile reports whether two numbers represent the same canonical E.164
// phone number (distinguishing country codes such as +1 vs +91).
func SameMobile(a, b string) bool {
	ta, tb := strings.TrimSpace(a), strings.TrimSpace(b)
	if ta == "" || tb == "" {
		return false
	}
	if ta == tb {
		return true
	}
	na, nb := NormalizeMobile(ta), NormalizeMobile(tb)
	return na != "" && na == nb
}
