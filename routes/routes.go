package routes

import (
	"split-udhar-apis/controllers"
	"split-udhar-apis/middleware"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func SetupRoutes(router *gin.Engine, db *gorm.DB) {
	// Canonical versioned API routes (/api/v1/...)
	v1 := router.Group("/api/v1")
	v1.Use(middleware.APIVersionMiddleware(middleware.CurrentAPIVersion, false))
	registerV1Routes(v1, db)

	// Legacy unversioned compatibility alias (/api/...) so older clients keep working.
	legacyAPI := router.Group("/api")
	legacyAPI.Use(middleware.APIVersionMiddleware(middleware.CurrentAPIVersion, true))
	registerV1Routes(legacyAPI, db)
}

func registerV1Routes(api *gin.RouterGroup, db *gorm.DB) {
	// API version metadata endpoint
	api.GET("/version", func(c *gin.Context) {
		c.JSON(200, gin.H{
			"success": true,
			"data": gin.H{
				"api_version":        c.GetString("api_version"),
				"current_version":    middleware.CurrentAPIVersion,
				"supported_versions": middleware.SupportedAPIVersions,
			},
		})
	})

	// Public routes
	AuthRoutes(api.Group("/auth"), db)

	// Public image serving route (proxies R2 with signed auth so public browsers never get 400)
	imgCtrl := controllers.NewImageController(nil)
	api.GET("/images/*key", imgCtrl.ServeImage)

	api.GET("/app/version", func(c *gin.Context) {
		c.JSON(200, gin.H{
			"success": true,
			"data": gin.H{
				"latest_version":            "2.0.2",
				"build_number":              17,
				"minimum_supported_version": "2.0.2",
				"update_url":                "https://play.google.com/store/apps/details?id=com.techwebcode.splitudhar",
				"release_notes":             []string{"UI Improvements & Balance Bug Fix"},
				"force_update":              false,
			},
		})
	})

	// Protected routes
	protected := api.Group("/")
	protected.Use(middleware.AuthMiddleware())

	protected.GET("/test", func(c *gin.Context) {
		c.JSON(200, gin.H{
			"success":     true,
			"api_version": c.GetString("api_version"),
			"user": gin.H{
				"user_id": c.GetUint("user_id"),
				"email":   c.GetString("email"),
				"mobile":  c.GetString("mobile"),
			},
		})
	})

	UserRoutes(protected.Group("/users"), db)
	TransactionRoutes(api, db)
	GroupRoutes(api, db)
	FCMRoutes(api, db)
}
