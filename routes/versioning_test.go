package routes

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"split-udhar-apis/middleware"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func setupVersionTestRouter(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)

	db, err := gorm.Open(sqlite.Open("file:versioning_test?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed opening sqlite test db: %v", err)
	}

	router := gin.New()
	SetupRoutes(router, db)
	return router
}

func TestAPIVersioning_V1AndLegacyRoutes(t *testing.T) {
	router := setupVersionTestRouter(t)

	// 1. Canonical /api/v1/version returns v1 metadata without deprecation headers.
	reqV1 := httptest.NewRequest(http.MethodGet, "/api/v1/version", nil)
	recV1 := httptest.NewRecorder()
	router.ServeHTTP(recV1, reqV1)

	if recV1.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/version status = %d, want 200", recV1.Code)
	}
	if got := recV1.Header().Get(middleware.HeaderAPIVersion); got != middleware.CurrentAPIVersion {
		t.Fatalf("/api/v1/version %s = %q, want %q", middleware.HeaderAPIVersion, got, middleware.CurrentAPIVersion)
	}
	if got := recV1.Header().Get(middleware.HeaderDeprecation); got != "" {
		t.Fatalf("/api/v1/version should not set %s header, got %q", middleware.HeaderDeprecation, got)
	}

	var v1Body struct {
		Success bool `json:"success"`
		Data    struct {
			APIVersion        string   `json:"api_version"`
			CurrentVersion    string   `json:"current_version"`
			SupportedVersions []string `json:"supported_versions"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recV1.Body.Bytes(), &v1Body); err != nil {
		t.Fatalf("failed decoding /api/v1/version response: %v", err)
	}
	if !v1Body.Success || v1Body.Data.CurrentVersion != "v1" || v1Body.Data.APIVersion != "v1" {
		t.Fatalf("unexpected /api/v1/version payload: %+v", v1Body)
	}

	// 2. Legacy /api/version still responds 200 with deprecation headers for older clients.
	reqLegacy := httptest.NewRequest(http.MethodGet, "/api/version", nil)
	recLegacy := httptest.NewRecorder()
	router.ServeHTTP(recLegacy, reqLegacy)

	if recLegacy.Code != http.StatusOK {
		t.Fatalf("GET /api/version status = %d, want 200", recLegacy.Code)
	}
	if got := recLegacy.Header().Get(middleware.HeaderAPIVersion); got != middleware.CurrentAPIVersion {
		t.Fatalf("/api/version %s = %q, want %q", middleware.HeaderAPIVersion, got, middleware.CurrentAPIVersion)
	}
	if got := recLegacy.Header().Get(middleware.HeaderDeprecation); got != "true" {
		t.Fatalf("/api/version %s = %q, want true", middleware.HeaderDeprecation, got)
	}
	if got := recLegacy.Header().Get(middleware.HeaderAPILegacy); got != "true" {
		t.Fatalf("/api/version %s = %q, want true", middleware.HeaderAPILegacy, got)
	}

	// 3. Existing app endpoints are mounted identically under /api/v1 and /api.
	for _, tc := range []struct {
		path       string
		wantStatus int
		wantLegacy bool
	}{
		{path: "/api/v1/app/version", wantStatus: http.StatusOK, wantLegacy: false},
		{path: "/api/app/version", wantStatus: http.StatusOK, wantLegacy: true},
		{path: "/api/v1/transactions/dashboard", wantStatus: http.StatusUnauthorized, wantLegacy: false},
		{path: "/api/transactions/dashboard", wantStatus: http.StatusUnauthorized, wantLegacy: true},
		{path: "/api/v1/groups", wantStatus: http.StatusUnauthorized, wantLegacy: false},
		{path: "/api/groups", wantStatus: http.StatusUnauthorized, wantLegacy: true},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != tc.wantStatus {
			t.Fatalf("GET %s status = %d, want %d", tc.path, rec.Code, tc.wantStatus)
		}
		if got := rec.Header().Get(middleware.HeaderAPIVersion); got != middleware.CurrentAPIVersion {
			t.Fatalf("GET %s %s = %q, want %q", tc.path, middleware.HeaderAPIVersion, got, middleware.CurrentAPIVersion)
		}
		gotDep := rec.Header().Get(middleware.HeaderDeprecation)
		if tc.wantLegacy && gotDep != "true" {
			t.Fatalf("GET %s expected %s=true, got %q", tc.path, middleware.HeaderDeprecation, gotDep)
		}
		if !tc.wantLegacy && gotDep != "" {
			t.Fatalf("GET %s expected empty %s, got %q", tc.path, middleware.HeaderDeprecation, gotDep)
		}
	}
}
