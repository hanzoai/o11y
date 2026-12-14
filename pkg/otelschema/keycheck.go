package otelschema

import (
	"net/netip"
	"regexp"
	"strings"
)

var (
	uuidRe     = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	ulidRe     = regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Z]{25}$`)
	hexTokenRe = regexp.MustCompile(`(?i)^[0-9a-f]{8,}$`)
	numericRe  = regexp.MustCompile(`^[+-]?\d+(\.\d+)?$`)
	longNumRe  = regexp.MustCompile(`\d{6,}`)
)

// IsCardinal reports whether a dotted JSON/attribute path contains a segment
// that appears to be a high-cardinality dynamic identifier (UUID, ULID, hex ID,
// numeric ID, IP address, email, or URL) unsuitable for promotion or indexing.
func IsCardinal(path string) bool {
	if path == "" {
		return false
	}
	for _, seg := range strings.Split(path, ".") {
		if isCardinalSegment(seg) {
			return true
		}
	}
	return false
}

func isCardinalSegment(seg string) bool {
	if seg == "" {
		return false
	}
	if uuidRe.MatchString(seg) || ulidRe.MatchString(seg) {
		return true
	}
	if numericRe.MatchString(seg) || longNumRe.MatchString(seg) {
		return true
	}
	if hexTokenRe.MatchString(seg) && strings.ContainsAny(seg, "0123456789") {
		return true
	}
	if _, err := netip.ParseAddr(seg); err == nil {
		return true
	}
	if strings.Contains(seg, "@") || strings.Contains(seg, "://") {
		return true
	}
	return false
}
