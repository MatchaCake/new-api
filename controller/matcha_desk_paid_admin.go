package controller

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const (
	matchaDeskAdminMarkAction  = "matcha_desk.test_account_mark"
	matchaDeskAdminClearAction = "matcha_desk.test_account_clear"
	matchaDeskAdminPaidAction  = "matcha_desk.paid_eligibility_grant"
)

func matchaDeskAdminTargetID(c *gin.Context) int {
	targetID, err := strconv.Atoi(c.Param("id"))
	if err != nil || targetID <= 0 {
		return 0
	}
	return targetID
}

func recordMatchaDeskAdminRequestAudit(c *gin.Context, action string, targetID int, success bool, reason string) {
	params := model.AuditFields{
		"target_user_id": targetID,
		"success":        success,
	}
	if reason != "" {
		params["failure_reason"] = reason
	}
	auditInfo := &model.AuditRequestInfo{
		Method:  c.Request.Method,
		Route:   c.FullPath(),
		Path:    c.FullPath(),
		Status:  c.Writer.Status(),
		Success: success,
	}
	model.RecordOperationAuditLog(
		c.GetInt("id"), c.GetInt("role"), "Matcha desk administrator eligibility operation",
		c.ClientIP(), action, params, auditOperatorInfo(c), auditInfo, c,
	)
	markAuditLogged(c)
}

func matchaDeskAdminError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, model.ErrMatchaDeskPaidDisabled):
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "error": "disabled"})
	case errors.Is(err, model.ErrMatchaDeskTestAccountRequired):
		c.JSON(http.StatusConflict, gin.H{"success": false, "error": "test_account_required"})
	case errors.Is(err, model.ErrMatchaDeskAdminTargetInvalid):
		c.JSON(http.StatusForbidden, gin.H{"success": false, "error": "invalid_test_account"})
	case errors.Is(err, gorm.ErrRecordNotFound):
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "user_not_found"})
	default:
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "error": "unavailable"})
	}
}

// MatchaMarkDeskTestAccount marks a dedicated operator-controlled test user.
func MatchaMarkDeskTestAccount(c *gin.Context) {
	targetID := matchaDeskAdminTargetID(c)
	success := false
	reason := ""
	defer func() { recordMatchaDeskAdminRequestAudit(c, matchaDeskAdminMarkAction, targetID, success, reason) }()
	if targetID <= 0 {
		reason = "invalid_user_id"
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "invalid_user_id"})
		return
	}
	if err := model.SetMatchaDeskTestAccount(targetID, c.GetInt("id")); err != nil {
		reason = "operation_failed"
		matchaDeskAdminError(c, err)
		return
	}
	success = true
	common.ApiSuccess(c, nil)
}

// MatchaClearDeskTestAccount removes the marker only before a manual paid
// eligibility grant. It never removes lifetime paid eligibility.
func MatchaClearDeskTestAccount(c *gin.Context) {
	targetID := matchaDeskAdminTargetID(c)
	success := false
	reason := ""
	defer func() { recordMatchaDeskAdminRequestAudit(c, matchaDeskAdminClearAction, targetID, success, reason) }()
	if targetID <= 0 {
		reason = "invalid_user_id"
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "invalid_user_id"})
		return
	}
	if err := model.ClearMatchaDeskTestAccount(targetID, c.GetInt("id")); err != nil {
		reason = "operation_failed"
		matchaDeskAdminError(c, err)
		return
	}
	success = true
	common.ApiSuccess(c, nil)
}

// MatchaSetDeskPaidForTestAccount grants lifetime qualification only to an
// account carrying the explicit test marker.
func MatchaSetDeskPaidForTestAccount(c *gin.Context) {
	targetID := matchaDeskAdminTargetID(c)
	success := false
	reason := ""
	defer func() { recordMatchaDeskAdminRequestAudit(c, matchaDeskAdminPaidAction, targetID, success, reason) }()
	if targetID <= 0 {
		reason = "invalid_user_id"
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "invalid_user_id"})
		return
	}
	if err := model.SetMatchaDeskPaidForTestAccount(targetID, c.GetInt("id")); err != nil {
		reason = "operation_failed"
		matchaDeskAdminError(c, err)
		return
	}
	success = true
	common.ApiSuccess(c, nil)
}
