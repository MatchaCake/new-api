package router

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/gin-gonic/gin"
)

func registerMatchaDeskTicket(api *gin.RouterGroup) {
	api.POST("/user/self/desk-remote-ticket", middleware.DisableCache(), middleware.MatchaDeskTicketGate,
		middleware.UserAuth(), middleware.MatchaDeskTicketRateLimit(), controller.MatchaIssueDeskTicket)
	common.LogMatchaPetsKeyProblems(common.MatchaPetsStatusPublicKeysEnv)
	api.POST("/matcha/desk-pets/account-states", middleware.DisableCache(), controller.MatchaDeskPetsAccountStates)
}
