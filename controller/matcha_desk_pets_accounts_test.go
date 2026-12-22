package controller

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// matchaPetsVectors is the file layout both sides of the pets contract use.
type matchaPetsVectors struct {
	Now        int64             `json:"now"`
	PublicKeys map[string]string `json:"public_keys"`
	Cases      []struct {
		Name    string            `json:"name"`
		Valid   bool              `json:"valid"`
		Token   string            `json:"token,omitempty"`
		Headers map[string]string `json:"headers,omitempty"`
		Body    string            `json:"body,omitempty"`
	} `json:"cases"`
}

// loadMatchaPetsVectors reads a sample file of the desk-pets side, or skips
// when MATCHA_TEST_VECTORS_DIR does not have it.
func loadMatchaPetsVectors(t *testing.T, name string) (matchaPetsVectors, map[string]ed25519.PublicKey) {
	t.Helper()
	dir := os.Getenv("MATCHA_TEST_VECTORS_DIR")
	if dir == "" {
		t.Skip("MATCHA_TEST_VECTORS_DIR not set")
	}
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if os.IsNotExist(err) {
		t.Skip(name + " not there")
	}
	require.NoError(t, err)
	var v matchaPetsVectors
	require.NoError(t, json.Unmarshal(raw, &v))
	require.NotEmpty(t, v.Cases)
	keys := map[string]ed25519.PublicKey{}
	for kid, encoded := range v.PublicKeys {
		key, err := base64.RawURLEncoding.DecodeString(encoded)
		require.NoError(t, err)
		keys[kid] = key
	}
	return v, keys
}

func TestMatchaPetsPublicKeysRefuseMalformedConfiguration(t *testing.T) {
	const env = "MATCHA_PETS_STATUS_PUBLIC_KEYS"
	key := func() string {
		pub, _, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		return base64.RawURLEncoding.EncodeToString(pub)
	}
	a, b, c := key(), key(), key()
	for value, want := range map[string]int{
		"a:" + a:                           1,
		" a:" + a + " , b-2.x_:" + b + " ": 2,
		"":                                 0,
		"a":                                0,
		":" + a:                            0,
		"a:" + a + ",":                     0,
		"a:" + a + ",a:" + b:               0,
		"a:" + a + ",b:" + b + ",c:" + c:   0,
		"a:" + a + "=":                     0,
		"a:" + a[:42]:                      0,
		"a:" + a + ",b:" + b[:42]:          0,
		"a b:" + a:                         0,
		"a:" + a + "\n":                    1,
		"a:" + strings.Repeat("!", 43):     0,
		"a:" + hex.EncodeToString(make([]byte, 32)): 0,
	} {
		t.Setenv(env, value)
		assert.Len(t, common.MatchaPetsPublicKeys(env), want, "%q", value)
	}
}

func TestMatchaDeskPetsAccountStates(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.MatchaPublicId{}))
	require.NoError(t, db.Create(&model.User{Id: 501, Username: "pets-author", AffCode: "pa501", Status: common.UserStatusEnabled}).Error)
	known, err := model.EnsureMatchaPublicId(501)
	require.NoError(t, err)

	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	_, otherPriv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	engine := gin.New()
	engine.POST("/states", MatchaDeskPetsAccountStates)

	type call struct {
		key             ed25519.PrivateKey
		kid, body, sent string
		age             int64
		header          func(http.Header)
	}
	send := func(in call) *httptest.ResponseRecorder {
		timestamp := strconv.FormatInt(time.Now().Unix()-in.age, 10)
		digest := sha256.Sum256([]byte(in.body))
		signature := ed25519.Sign(in.key, []byte("matcha-pets-account-states/1\n"+timestamp+"\n"+hex.EncodeToString(digest[:])))
		sent := in.body
		if in.sent != "" {
			sent = in.sent
		}
		req := httptest.NewRequest(http.MethodPost, "/states", bytes.NewReader([]byte(sent)))
		req.Header.Set("X-Pets-Kid", in.kid)
		req.Header.Set("X-Pets-Timestamp", timestamp)
		req.Header.Set("X-Pets-Signature", base64.RawURLEncoding.EncodeToString(signature))
		if in.header != nil {
			in.header(req.Header)
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		return w
	}
	good := call{key: priv, kid: "k1", body: `{"ids":["` + known + `","au_aaaaaaaaaaaaaaaa"]}`}

	t.Setenv("MATCHA_PETS_STATUS_PUBLIC_KEYS", "")
	assert.Equal(t, http.StatusNotFound, send(good).Code, "not configured")
	t.Setenv("MATCHA_PETS_STATUS_PUBLIC_KEYS", "k1:"+base64.RawURLEncoding.EncodeToString(pub))

	w := send(good)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.JSONEq(t, `{"success":true,"data":{"states":{"`+known+`":"active","au_aaaaaaaaaaaaaaaa":"unknown"}}}`, w.Body.String(),
		"states only, nothing else about the account")

	for name, tc := range map[string]struct {
		in   call
		code int
	}{
		"another key":         {call{key: otherPriv, kid: "k1", body: good.body}, http.StatusUnauthorized},
		"unknown kid":         {call{key: priv, kid: "k2", body: good.body}, http.StatusUnauthorized},
		"too old":             {call{key: priv, kid: "k1", body: good.body, age: 125}, http.StatusUnauthorized},
		"from the future":     {call{key: priv, kid: "k1", body: good.body, age: -125}, http.StatusUnauthorized},
		"body changed":        {call{key: priv, kid: "k1", body: good.body, sent: `{"ids":["au_bbbbbbbbbbbbbbbb"]}`}, http.StatusUnauthorized},
		"no signature":        {call{key: priv, kid: "k1", body: good.body, header: func(h http.Header) { h.Del("X-Pets-Signature") }}, http.StatusUnauthorized},
		"two kids":            {call{key: priv, kid: "k1", body: good.body, header: func(h http.Header) { h.Add("X-Pets-Kid", "k1") }}, http.StatusUnauthorized},
		"other timestamp":     {call{key: priv, kid: "k1", body: good.body, header: func(h http.Header) { h.Set("X-Pets-Timestamp", strconv.FormatInt(time.Now().Unix()+1, 10)) }}, http.StatusUnauthorized},
		"signed timestamp +":  {call{key: priv, kid: "k1", body: good.body, header: func(h http.Header) { h.Set("X-Pets-Timestamp", "+"+h.Get("X-Pets-Timestamp")) }}, http.StatusUnauthorized},
		"no ids":              {call{key: priv, kid: "k1", body: `{"ids":[]}`}, http.StatusBadRequest},
		"not a public number": {call{key: priv, kid: "k1", body: `{"ids":["501"]}`}, http.StatusBadRequest},
		"201 ids":             {call{key: priv, kid: "k1", body: `{"ids":["` + strings.Repeat(known+`","`, 200) + known + `"]}`}, http.StatusBadRequest},
		"200 ids":             {call{key: priv, kid: "k1", body: `{"ids":["` + strings.Repeat(known+`","`, 199) + known + `"]}`}, http.StatusOK},
		"oversized body":      {call{key: priv, kid: "k1", body: `{"ids":["` + known + `"]}` + strings.Repeat(" ", 16<<10)}, http.StatusBadRequest},
		"not JSON":            {call{key: priv, kid: "k1", body: `ids`}, http.StatusBadRequest},
	} {
		assert.Equal(t, tc.code, send(tc.in).Code, name)
	}
}

func TestMatchaDeskPetsStatusVectorsFromPets(t *testing.T) {
	v, keys := loadMatchaPetsVectors(t, "pets/status-requests.json")
	for _, tc := range v.Cases {
		header := http.Header{}
		for name, value := range tc.Headers {
			header.Set(name, value)
		}
		var request struct {
			Ids []string `json:"ids"`
		}
		ok := validPetsStatusSignature(keys, header, []byte(tc.Body), v.Now) &&
			common.Unmarshal([]byte(tc.Body), &request) == nil && len(request.Ids) >= 1 && len(request.Ids) <= petsStatusMaxIds
		for _, id := range request.Ids {
			ok = ok && model.ValidMatchaPublicId(id)
		}
		assert.Equal(t, tc.Valid, ok, tc.Name)
	}
}

// The pets audience carries the public number; the other two the user id.
func TestMatchaDeskPetsTicketCarriesThePublicNumber(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.MatchaPublicId{}, &model.MatchaDeskPaidEligibility{}))
	require.NoError(t, db.Create(&model.User{Id: 502, Username: "pets-user", AffCode: "pa502", Status: common.UserStatusEnabled}).Error)
	require.NoError(t, db.Create(&model.MatchaDeskPaidEligibility{UserId: 502, FirstPaidAt: 1, Source: "admin"}).Error)
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	t.Setenv("MATCHA_DESK_TICKETS_ENABLED", "true")
	t.Setenv("MATCHA_DESK_TICKET_SEED_FILE", "")
	t.Setenv("MATCHA_DESK_TICKET_SEED", base64.RawURLEncoding.EncodeToString(priv.Seed()))
	engine := gin.New()
	engine.POST("/ticket", func(c *gin.Context) {
		c.Set("id", 502)
		c.Set("role", common.RoleCommonUser)
		c.Set("session_id", "s")
		c.Set("auth_version", int64(1))
		c.Set("session_version", int64(1))
	}, MatchaIssueDeskTicket)
	devicePub, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	device := base64.RawURLEncoding.EncodeToString(devicePub)
	issue := func(audience string) (int, jwt.MapClaims, map[string]any) {
		body, err := json.Marshal(map[string]string{"device": device, "audience": audience})
		require.NoError(t, err)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/ticket", bytes.NewReader(body)))
		if w.Code != http.StatusOK {
			return w.Code, nil, nil
		}
		var out struct {
			Data struct {
				Ticket string `json:"ticket"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		claims := jwt.MapClaims{}
		token, err := jwt.ParseWithClaims(out.Data.Ticket, claims, func(*jwt.Token) (any, error) { return pub, nil }, jwt.WithValidMethods([]string{"EdDSA"}))
		require.NoError(t, err)
		return w.Code, claims, token.Header
	}
	number, err := model.EnsureMatchaPublicId(502)
	require.NoError(t, err)
	for audience, want := range map[string][2]string{
		"":                   {"matcha-desk-remote", "502"},
		"matcha-desk-remote": {"matcha-desk-remote", "502"},
		"matcha-desk-sync":   {"matcha-desk-sync", "502"},
		"matcha-desk-pets":   {"matcha-desk-pets", number},
	} {
		code, claims, header := issue(audience)
		require.Equal(t, http.StatusOK, code, audience)
		assert.Equal(t, want[0], claims["aud"], audience)
		assert.Equal(t, want[1], claims["sub"], audience)
		assert.Equal(t, true, claims["paid"], audience)
		assert.Equal(t, device, claims["device"], audience)
		assert.Equal(t, claims["iat"].(float64)+120, claims["exp"], audience)
		assert.Equal(t, "matcha-desk-ticket+jwt", header["typ"], audience)
		assert.Len(t, claims, 8, "no other claim, audience %q", audience)
	}
	code, _, _ := issue("new-api-tip")
	assert.Equal(t, http.StatusBadRequest, code)
}
