package controller

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
)

func MatchaIssueDeskTicket(c *gin.Context) {
	identity, ok := middleware.GetSessionAuthIdentity(c)
	if !ok || c.GetBool("use_access_token") {
		c.JSON(http.StatusUnauthorized, gin.H{"success": false, "error": "login_required"})
		return
	}
	var request struct {
		Device string `json:"device"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 512)
	if err := common.DecodeJson(c.Request.Body, &request); err != nil || !validDeskDevice(request.Device) {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "invalid_device"})
		return
	}
	key := common.MatchaDeskSigningKey()
	if key == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "error": "disabled"})
		return
	}
	// UserAuth put the role of the session's user row (read from the database
	// on every request) into the context; administrators and root qualify.
	paid, err := model.MatchaDeskRemoteEligible(identity.UserID, c.GetInt("role"))
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "error": "eligibility_unavailable"})
		return
	}
	ticket, err := signDeskTicket(key, identity.UserID, request.Device, paid, time.Now())
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "error": "issuer_unavailable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{"ticket": ticket}})
}

func validDeskDevice(device string) bool {
	if len(device) != 43 {
		return false
	}
	key, err := base64.RawURLEncoding.Strict().DecodeString(device)
	return err == nil && len(key) == ed25519.PublicKeySize
}

func signDeskTicket(key ed25519.PrivateKey, userID int, device string, paid bool, now time.Time) (string, error) {
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	ticket := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{
		"iss": "new-api", "aud": "matcha-desk-remote", "sub": strconv.Itoa(userID),
		"iat": now.Unix(), "exp": now.Unix() + 120, "device": device,
		"jti": base64.RawURLEncoding.EncodeToString(nonce[:]), "paid": paid,
	})
	ticket.Header["typ"] = "matcha-desk-ticket+jwt"
	return ticket.SignedString(key)
}
