package router

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/gin-gonic/gin"
)

func registerMatchaWalletTips(api *gin.RouterGroup) {
	common.LogMatchaPetsKeyProblems(common.MatchaPetsVoucherPublicKeysEnv)

	tips := api.Group("/user/self/wallet/tips", middleware.DisableCache(), middleware.UserAuth())
	tips.POST("", middleware.MatchaWalletTipRateLimit(), controller.CreateWalletTip)
	read := tips.Group("", middleware.MatchaWalletTipReadRateLimit())
	read.GET("", controller.ListWalletTips)
	read.GET("/allowance", controller.GetWalletTipAllowance)
	read.GET("/by-key/:key", controller.GetWalletTipByKey)

	admin := api.Group("/matcha/wallet-tips/admin", middleware.DisableCache(), middleware.AdminAuth())
	admin.POST("/:tip_id/reverse", controller.ReverseWalletTip)
	admin.POST("/freeze", controller.FreezeWalletTips)
	admin.GET("/summary", controller.GetWalletTipSummary)
}
