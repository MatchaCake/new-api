package controller

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

// Fork (抹茶公益站): the desk-pets reviewer asks whether the authors of public
// pets still have a usable account.
//
//	POST /api/matcha/desk-pets/account-states   {"ids": ["au_…"]}  (1-200)
//	X-Pets-Kid, X-Pets-Timestamp (seconds), X-Pets-Signature (base64url)
//
// The signature covers the timestamp and the SHA-256 of the body with a key
// that signs nothing else. Without MATCHA_PETS_STATUS_PUBLIC_KEYS the route
// answers 404. The answer holds one state per number and no account data.

const (
	petsStatusSignContext = "matcha-pets-account-states/1\n"
	petsStatusMaxSkew     = 120
	petsStatusMaxIds      = 200
	petsStatusMaxBody     = 16 << 10
)

var petsStatusTimestampPattern = regexp.MustCompile(`^[1-9][0-9]{0,11}$`)

func MatchaDeskPetsAccountStates(c *gin.Context) {
	keys := common.MatchaPetsPublicKeys(common.MatchaPetsStatusPublicKeysEnv)
	if keys == nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "error": "not_found"})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, petsStatusMaxBody))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "invalid_request"})
		return
	}
	if !validPetsStatusSignature(keys, c.Request.Header, body, time.Now().Unix()) {
		c.JSON(http.StatusUnauthorized, gin.H{"success": false, "error": "invalid_signature"})
		return
	}
	var request struct {
		Ids []string `json:"ids"`
	}
	if err := common.Unmarshal(body, &request); err != nil || len(request.Ids) == 0 || len(request.Ids) > petsStatusMaxIds {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "invalid_request"})
		return
	}
	for _, id := range request.Ids {
		if !model.ValidMatchaPublicId(id) {
			c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "invalid_request"})
			return
		}
	}
	states, err := model.MatchaAccountStates(request.Ids)
	if err != nil {
		logger.LogError(c.Request.Context(), common.LogText("desk-pets account states failed: %s", err.Error()))
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "error": "unavailable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{"states": states}})
}

func validPetsStatusSignature(keys map[string]ed25519.PublicKey, header http.Header, body []byte, now int64) bool {
	kid, timestamp, encoded := header.Values("X-Pets-Kid"), header.Values("X-Pets-Timestamp"), header.Values("X-Pets-Signature")
	if len(kid) != 1 || len(timestamp) != 1 || len(encoded) != 1 {
		return false
	}
	key := keys[kid[0]]
	if key == nil || !petsStatusTimestampPattern.MatchString(timestamp[0]) {
		return false
	}
	sentAt, err := strconv.ParseInt(timestamp[0], 10, 64)
	if err != nil || sentAt < now-petsStatusMaxSkew || sentAt > now+petsStatusMaxSkew {
		return false
	}
	signature, err := base64.RawURLEncoding.Strict().DecodeString(encoded[0])
	if err != nil || len(signature) != ed25519.SignatureSize {
		return false
	}
	digest := sha256.Sum256(body)
	message := petsStatusSignContext + timestamp[0] + "\n" + hex.EncodeToString(digest[:])
	return ed25519.Verify(key, []byte(message), signature)
}
