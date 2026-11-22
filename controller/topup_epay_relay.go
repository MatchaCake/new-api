package controller

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"html/template"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/epayv2"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"

	"github.com/gin-gonic/gin"
)

// Fork: Epay relay for the Matcha apps.
//
// Released apps cannot post a form. They append RequestEpay's "data" to its
// "url" as a query string (decoding and re-encoding whatever query "url"
// already has) and open the result in the system browser. They accept only an
// https url, and the desktop app only this site's own relay path. "url" is
// therefore always this relay for them, never the gateway's address.
//
// In RSA mode the order is created by the server and the gateway answers with
// a payment URL. The app gets that URL as an opaque value in "data" together
// with a ticket of this site, and the relay page sends the browser on to it
// unchanged, as the web console does. Nothing signed with the merchant key
// reaches the app or the browser, and only URLs this site issued are followed.
//
// Links opened before orders were created by the server carry the signed order
// form itself. The relay still re-posts such a form, unchanged, to the gateway
// configured in PayAddress (its /api/pay/submit does not accept a GET), and
// only when it carries this merchant's own signature for this merchant id.

const epayRelayPath = "/api/user/epay/relay"

// tearoomUserAgentPrefix is what every tearoom build sends on API calls, and
// what the desktop app sends when it starts a payment.
const tearoomUserAgentPrefix = "MatchaTearoom/"

// epayRelayEdgeOneURLEnv names the site origin used when the request came
// through the mainland Tencent EdgeOne mirror. EdgeOne fetches from the main
// domain, so the Host header alone cannot tell the mirror apart.
const epayRelayEdgeOneURLEnv = "MATCHA_EPAY_RELAY_EDGEONE_URL"

// epayRelayLinkLifetime is how long an issued payment link can be opened. How
// long the order itself can be paid is up to the gateway.
const epayRelayLinkLifetime = 24 * time.Hour

// epayRelayFields are the order fields epayv2.Client.Purchase produces.
var epayRelayFields = []string{"money", "name", "notify_url", "out_trade_no", "pid", "return_url", "sign", "sign_type", "timestamp", "type"}

const epayRelayScript = `document.getElementById("epay-relay").submit();`

const epayRelayLinkScript = `location.replace(document.getElementById("epay-relay").dataset.to);`

const epayRelayStyle = `body{font-family:system-ui,-apple-system,"PingFang SC","Microsoft YaHei",sans-serif;max-width:28rem;margin:4rem auto;padding:0 1rem;color:#243024;text-align:center;line-height:1.6}button{font-size:1rem;padding:.6rem 1.8rem;border:0;border-radius:.5rem;background:#5b8c3a;color:#fff;cursor:pointer}a{display:inline-block;padding:.6rem 1.8rem;border-radius:.5rem;background:#5b8c3a;color:#fff;text-decoration:none}`

var epayRelayPage = template.Must(template.New("relay").Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><meta name="robots" content="noindex,nofollow"><title>{{.Title}}</title><style>` + epayRelayStyle + `</style></head>
<body>{{if .Action}}<form id="epay-relay" method="post" action="{{.Action}}">
{{range .Fields}}<input type="hidden" name="{{.Name}}" value="{{.Value}}">
{{end}}<p>正在跳转到支付页面，请稍候…</p><p>如果几秒后还没有跳转，请点下面的按钮。</p><button type="submit">继续支付</button>
</form>
<script>` + epayRelayScript + `</script>{{else if .PayURL}}<p>正在跳转到支付页面，请稍候…</p><p>如果几秒后还没有跳转，请点下面的按钮。</p><p><a id="epay-relay" href="{{.PayURL}}" data-to="{{.PayURL}}">继续支付</a></p>
<script>` + epayRelayLinkScript + `</script>{{else}}<p>{{.Message}}</p>{{end}}
</body></html>
`))

func cspHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}

// No form-action: the gateway's own page continues to the cashier and a
// redirect there must not be blocked.
var epayRelayCSP = "default-src 'none'; script-src " + cspHash(epayRelayScript) + " " + cspHash(epayRelayLinkScript) + "; style-src " + cspHash(epayRelayStyle) + "; base-uri 'none'; frame-ancestors 'none'"

type epayRelayField struct{ Name, Value string }

type epayRelayView struct {
	Title, Message, Action string
	Fields                 []epayRelayField
	PayURL                 string
}

func renderEpayRelay(c *gin.Context, status int, view epayRelayView) {
	h := c.Writer.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store, max-age=0")
	h.Set("Pragma", "no-cache")
	h.Set("Expires", "0")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
	h.Set("X-Robots-Tag", "noindex, nofollow")
	h.Set("Content-Security-Policy", epayRelayCSP)
	var buf bytes.Buffer
	if err := epayRelayPage.Execute(&buf, view); err != nil {
		c.Status(http.StatusInternalServerError)
		return
	}
	c.Status(status)
	_, _ = c.Writer.Write(buf.Bytes())
}

func epayRelayError(c *gin.Context, status int, message string) {
	renderEpayRelay(c, status, epayRelayView{Title: "无法跳转到支付页面", Message: message})
}

// epayRelayParams keeps only the known order fields; each must appear exactly once.
func epayRelayParams(values url.Values) (map[string]string, bool) {
	params := make(map[string]string, len(epayRelayFields))
	for _, name := range epayRelayFields {
		v, present := values[name]
		if !present {
			continue
		}
		if len(v) != 1 {
			return nil, false
		}
		params[name] = v[0]
	}
	for _, name := range []string{"pid", "out_trade_no", "money", "sign", "sign_type"} {
		if params[name] == "" {
			return nil, false
		}
	}
	return params, true
}

// EpayRelay serves GET and POST /api/user/epay/relay.
func EpayRelay(c *gin.Context) {
	if !isEpayRSA() {
		epayRelayError(c, http.StatusNotFound, "本站没有开启这种支付方式。")
		return
	}
	var values url.Values
	if c.Request.Method == http.MethodPost {
		if err := c.Request.ParseForm(); err != nil {
			epayRelayError(c, http.StatusBadRequest, "支付参数无效，请回到应用重新发起充值。")
			return
		}
		values = c.Request.PostForm
	} else {
		values = c.Request.URL.Query()
		if values.Has("pay_url") {
			followEpayRelayLink(c, values)
			return
		}
	}
	// Cheap shape checks first; building the client parses the RSA keys.
	params, ok := epayRelayParams(values)
	if !ok || params["pid"] != strings.TrimSpace(operation_setting.EpayId) {
		epayRelayError(c, http.StatusBadRequest, "支付参数无效，请回到应用重新发起充值。")
		return
	}
	client, _ := getEpayService().(*epayv2.Client)
	if client == nil {
		epayRelayError(c, http.StatusNotFound, "本站没有开启这种支付方式。")
		return
	}
	if params["pid"] != client.PartnerID || !client.VerifyMerchantSignature(params) {
		epayRelayError(c, http.StatusBadRequest, "支付参数无效，请回到应用重新发起充值。")
		return
	}
	names := make([]string, 0, len(params))
	for name := range params {
		names = append(names, name)
	}
	sort.Strings(names)
	fields := make([]epayRelayField, 0, len(names))
	for _, name := range names {
		fields = append(fields, epayRelayField{Name: name, Value: params[name]})
	}
	renderEpayRelay(c, http.StatusOK, epayRelayView{Title: "正在跳转到支付页面", Action: client.SubmitURL(), Fields: fields})
}

// siteOrigin returns "https://host" for an https site address, else "".
func siteOrigin(address string) string {
	u, err := url.Parse(strings.TrimSpace(address))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return ""
	}
	return "https://" + strings.ToLower(u.Host)
}

func viaEdgeOne(c *gin.Context) bool {
	return strings.Contains(strings.ToLower(c.GetHeader("Cdn-Loop")), "tencentedgeone")
}

// epayRelayOrigin picks which of this site's own https origins the browser
// should open: the EdgeOne mirror for requests that came through it, else the
// origin matching the request Host, else ServerAddress. Never a host taken
// from the request that is not one of the configured addresses.
func epayRelayOrigin(c *gin.Context) string {
	primary := siteOrigin(system_setting.ServerAddress)
	edgeOne := siteOrigin(os.Getenv(epayRelayEdgeOneURLEnv))
	if edgeOne != "" && viaEdgeOne(c) {
		return edgeOne
	}
	host := strings.ToLower(c.Request.Host)
	if h, port, err := net.SplitHostPort(host); err == nil && port == "443" {
		host = h
	}
	for _, origin := range []string{primary, siteOrigin(operation_setting.CustomCallbackAddress), edgeOne} {
		if origin != "" && origin == "https://"+host {
			return origin
		}
	}
	return primary
}

// epayRelayTicket authenticates a payment link issued by this site.
func epayRelayTicket(tradeNo, payURL, expires string) string {
	return common.GenerateHMACWithKey([]byte("epay-relay-v1:"+common.CryptoSecret), tradeNo+"\n"+expires+"\n"+payURL)
}

// followEpayRelayLink sends the browser to the payment URL of a link
// epayCheckoutFor issued. The URL travels as one query value, so an app
// re-encoding the query cannot alter it, and the page's script opens it as is
// (the href, used only without JavaScript, is normalized by html/template).
func followEpayRelayLink(c *gin.Context, values url.Values) {
	payURL, expires := values.Get("pay_url"), values.Get("expires")
	ticket := epayRelayTicket(values.Get("out_trade_no"), payURL, expires)
	if !hmac.Equal([]byte(ticket), []byte(values.Get("ticket"))) {
		epayRelayError(c, http.StatusBadRequest, "支付链接无效，请回到应用重新发起充值。")
		return
	}
	if deadline, err := strconv.ParseInt(expires, 10, 64); err != nil || time.Now().Unix() > deadline {
		epayRelayError(c, http.StatusGone, "支付链接已过期，请回到应用重新发起充值。")
		return
	}
	renderEpayRelay(c, http.StatusOK, epayRelayView{Title: "正在跳转到支付页面", PayURL: payURL})
}

// epayCheckoutFor turns a started purchase into the url and data an order
// endpoint answers with: a relay link for the Matcha apps in RSA mode, what
// startEpayPurchase returned for everyone else.
func epayCheckoutFor(c *gin.Context, tradeNo, payURL string, params map[string]string) (string, map[string]string) {
	if !isEpayRSA() || !strings.HasPrefix(c.GetHeader("User-Agent"), tearoomUserAgentPrefix) {
		return payURL, params
	}
	origin := epayRelayOrigin(c)
	if origin == "" {
		return payURL, params
	}
	expires := strconv.FormatInt(time.Now().Add(epayRelayLinkLifetime).Unix(), 10)
	return origin + epayRelayPath, map[string]string{
		"out_trade_no": tradeNo, // the apps poll the order by this
		"pay_url":      payURL,
		"expires":      expires,
		"ticket":       epayRelayTicket(tradeNo, payURL, expires),
	}
}
