package routes

import (
	"split-udhar-apis/controllers"
	"split-udhar-apis/middleware"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func TransactionRoutes(router *gin.RouterGroup, db *gorm.DB) {

	controller := controllers.NewTransactionController(db)

	transactions := router.Group("/transactions")

	transactions.Use(middleware.AuthMiddleware())

	{
		transactions.POST("", controller.Create)

		transactions.GET("", controller.GetAll)

		transactions.GET("/dashboard", controller.Dashboard)

		transactions.GET("/friends/removed", controller.GetRemovedFriends)

		transactions.POST("/friends/remove", controller.RemoveFriend)

		transactions.POST("/friends/restore", controller.RestoreFriend)

		transactions.GET("/logs/:id", controller.GetEditLogs)

		transactions.GET("/:mobile", controller.GetHistory)

		transactions.PUT("/:id", controller.Update)

		transactions.PUT("/:id/archive", controller.Archive)

		transactions.PUT("/:id/unarchive", controller.Unarchive)

		transactions.DELETE("/:id", controller.Delete)
	}
}
