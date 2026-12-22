package controller

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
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
		Device   string `json:"device"`
		Audience string `json:"audience"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 512)
	if err := common.DecodeJson(c.Request.Body, &request); err != nil || !validDeskDevice(request.Device) {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "invalid_device"})
		return
	}
	audience, ok := deskTicketAudience(request.Audience)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "invalid_audience"})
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
	subject := strconv.Itoa(identity.UserID)
	if audience == deskAudiencePets {
		// The pet gallery only ever learns the account's public number.
		if subject, err = model.EnsureMatchaPublicId(identity.UserID); err != nil {
			logger.LogError(c.Request.Context(), common.LogText("desk-pets public id failed: %s", err.Error()))
			c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "error": "issuer_unavailable"})
			return
		}
	}
	ticket, err := signDeskTicket(key, subject, request.Device, audience, paid, time.Now())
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

// Tickets name the service they are for. The desk client asks for
// "matcha-desk-sync" when it opens a sync session, "matcha-desk-pets" for the
// pet gallery, and sends nothing (the remote relay's audience) otherwise; any
// other value is refused, so a ticket for one service is never accepted by
// another.
const (
	deskAudienceRemote = "matcha-desk-remote"
	deskAudienceSync   = "matcha-desk-sync"
	deskAudiencePets   = "matcha-desk-pets"
)

func deskTicketAudience(requested string) (string, bool) {
	switch requested {
	case "", deskAudienceRemote:
		return deskAudienceRemote, true
	case deskAudienceSync, deskAudiencePets:
		return requested, true
	}
	return "", false
}

// signDeskTicket signs a two-minute ticket. subject is the user id, or the
// public number for the pet gallery.
func signDeskTicket(key ed25519.PrivateKey, subject, device, audience string, paid bool, now time.Time) (string, error) {
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	ticket := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{
		"iss": "new-api", "aud": audience, "sub": subject,
		"iat": now.Unix(), "exp": now.Unix() + 120, "device": device,
		"jti": base64.RawURLEncoding.EncodeToString(nonce[:]), "paid": paid,
	})
	ticket.Header["typ"] = "matcha-desk-ticket+jwt"
	return ticket.SignedString(key)
}
