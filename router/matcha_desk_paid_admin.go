package router

import (
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/gin-gonic/gin"
)

func registerMatchaDeskPaidAdmin(api *gin.RouterGroup) {
	admin := api.Group("/matcha/desk-remote/admin", middleware.AdminAuth())
	admin.POST("/test-accounts/:id", controller.MatchaMarkDeskTestAccount)
	admin.DELETE("/test-accounts/:id", controller.MatchaClearDeskTestAccount)
	admin.POST("/paid/:id", controller.MatchaSetDeskPaidForTestAccount)
}
