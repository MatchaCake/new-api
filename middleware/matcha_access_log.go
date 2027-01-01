package middleware

import (
	"net/url"
	"strings"
)

// matchaAccessLogQuery is the query the access log prints (fork). The channel
// search also finds channels by their exact key, so its keyword can be a
// complete channel key; it is masked there and nowhere else.
func matchaAccessLogQuery(u *url.URL) url.Values {
	query := u.Query()
	if query.Has("keyword") && strings.TrimRight(u.Path, "/") == "/api/channel/search" {
		query.Set("keyword", "***masked***")
	}
	return query
}
