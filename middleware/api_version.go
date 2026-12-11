package middleware

import "github.com/gin-gonic/gin"

const (
	// CurrentAPIVersion is the active default API version served by this backend.
	CurrentAPIVersion = "v1"

	// HeaderAPIVersion carries the resolved API version in responses (and optional client hint).
	HeaderAPIVersion = "X-API-Version"
	// HeaderAPILegacy marks unversioned /api/* compatibility responses.
	HeaderAPILegacy = "X-API-Legacy"
	// HeaderDeprecation follows RFC 8594 deprecation signaling for unversioned routes.
	HeaderDeprecation = "Deprecation"
)

// SupportedAPIVersions lists all active version prefixes served by the server.
var SupportedAPIVersions = []string{CurrentAPIVersion}

// APIVersionMiddleware attaches version metadata to the request context and response headers.
// When legacyAlias is true, responses also include non-breaking deprecation headers.
func APIVersionMiddleware(version string, legacyAlias bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set("api_version", version)
		c.Header(HeaderAPIVersion, version)
		if legacyAlias {
			c.Header(HeaderDeprecation, "true")
			c.Header(HeaderAPILegacy, "true")
		}
		c.Next()
	}
}
