package middleware

// Fork-only (抹茶公益站): a request body limit for the /api routes.
//
// /api is registered before the relay routes and does not get their
// MaxBytesReader, and only a few anonymous routes use
// AnonymousRequestBodyLimit, so a signed-in user could send a body as large
// as the CDN lets through (100 MB on Cloudflare) to any /api route, and some
// handlers read it whole into memory.
//
// The limit depends on who is asking, which is only known after the route's
// own auth middleware has run, so the body is wrapped here and the limit is
// chosen when the handler first reads it: matcha_api_body_limit.admin_kb
// (16 MB) for administrators and root, user_kb (1 MB) for everyone else. A
// declared Content-Length above the limit fails on the first read without
// reading anything; a chunked body fails once it passes the limit. The error
// is an *http.MaxBytesError, which handlers that check
// common.IsRequestBodyTooLargeError answer with 413 and others with their
// usual invalid-request error. A Content-Length above both limits is answered
// 413 at once.

import (
	"io"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
)

// MatchaAPIRequestBodyLimit limits /api request bodies by the caller's role.
func MatchaAPIRequestBodyLimit() gin.HandlerFunc {
	return func(c *gin.Context) {
		setting := operation_setting.GetMatchaAPIBodyLimitSetting()
		if c.Request.Body == nil || c.Request.Body == http.NoBody {
			c.Next()
			return
		}
		if setting.UserKB > 0 && setting.AdminKB > 0 && c.Request.ContentLength > int64(max(setting.UserKB, setting.AdminKB))<<10 {
			c.AbortWithStatus(http.StatusRequestEntityTooLarge)
			return
		}
		c.Request.Body = &roleLimitedBody{c: c, body: c.Request.Body, setting: setting}
		c.Next()
	}
}

type roleLimitedBody struct {
	c       *gin.Context
	body    io.ReadCloser
	setting operation_setting.MatchaAPIBodyLimitSetting
	limit   int64 // decided on the first read; -1 = none
	read    int64
	err     error // once the limit is hit, every later read repeats it
}

func (b *roleLimitedBody) Read(p []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	if b.limit == 0 {
		limitKB := b.setting.UserKB
		if b.c.GetInt("role") >= common.RoleAdminUser {
			limitKB = b.setting.AdminKB
		}
		b.limit = -1
		if limitKB > 0 {
			b.limit = int64(limitKB) << 10
		}
		if b.limit > 0 && b.c.Request.ContentLength > b.limit {
			b.err = &http.MaxBytesError{Limit: b.limit}
			return 0, b.err
		}
	}
	if b.limit < 0 {
		return b.body.Read(p)
	}
	if b.read >= b.limit {
		// Allow one byte past the limit to tell "exactly at" from "over".
		var probe [1]byte
		n, err := b.body.Read(probe[:])
		if n > 0 {
			b.err = &http.MaxBytesError{Limit: b.limit}
			return 0, b.err
		}
		if err == nil {
			err = io.EOF
		}
		return 0, err
	}
	if remaining := b.limit - b.read; int64(len(p)) > remaining {
		p = p[:remaining]
	}
	n, err := b.body.Read(p)
	b.read += int64(n)
	return n, err
}

func (b *roleLimitedBody) Close() error {
	return b.body.Close()
}
