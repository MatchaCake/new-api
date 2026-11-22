package controller

import (
	"errors"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Calcium-Ion/go-epay/epay"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Fork tests for the Epay relay the Matcha apps open (topup_epay_relay.go).

const epayRelayTestSubmit = "https://pay.example.com/api/pay/submit"

func setupEpayRelayTest(t *testing.T) matchaEpayRSATestKeys {
	t.Helper()
	keys := setupMatchaEpayRSATest(t)
	originalServer, originalCallback := system_setting.ServerAddress, operation_setting.CustomCallbackAddress
	t.Cleanup(func() {
		system_setting.ServerAddress, operation_setting.CustomCallbackAddress = originalServer, originalCallback
	})
	system_setting.ServerAddress = "https://router.example.com"
	operation_setting.CustomCallbackAddress = "https://router.example.com"
	t.Setenv(epayRelayEdgeOneURLEnv, "https://cn.example.com")
	return keys
}

// signedEpayOrder is an order form as handed out before orders were created by
// the server, exactly as epayv2.Client.Purchase builds it.
func signedEpayOrder(t *testing.T, edit func(map[string]string)) map[string]string {
	t.Helper()
	notifyURL, _ := url.Parse("https://router.example.com/api/user/epay/notify")
	returnURL, _ := url.Parse("https://router.example.com/usage-logs")
	args := &epay.PurchaseArgs{Type: "alipay", ServiceTradeNo: "USR1NOrelay1700000000", Name: "抹茶公益站赞助", Money: "7.00",
		Device: epay.PC, NotifyUrl: notifyURL, ReturnUrl: returnURL}
	if edit != nil {
		// Purchase signs whatever it is given; edit the args through a map.
		m := map[string]string{"name": args.Name, "money": args.Money}
		edit(m)
		args.Name, args.Money = m["name"], m["money"]
	}
	_, params, err := getEpayService().Purchase(args)
	require.NoError(t, err)
	return params
}

func epayRelayRouter() *gin.Engine {
	r := gin.New()
	r.Any(epayRelayPath, EpayRelay)
	return r
}

func relayGET(r *gin.Engine, query string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, epayRelayPath+"?"+query, nil))
	return w
}

func relayPOST(r *gin.Engine, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, epayRelayPath, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func formValues(params map[string]string) url.Values {
	v := url.Values{}
	for k, val := range params {
		v.Set(k, val)
	}
	return v
}

var (
	relayFormRe  = regexp.MustCompile(`<form[^>]*>`)
	relayActRe   = regexp.MustCompile(`action="([^"]*)"`)
	relayInputRe = regexp.MustCompile(`<input type="hidden" name="([^"]*)" value="([^"]*)">`)
)

type relayForm struct {
	forms  int
	action string
	fields map[string]string
}

func parseRelayForm(t *testing.T, body string) relayForm {
	t.Helper()
	f := relayForm{fields: map[string]string{}}
	forms := relayFormRe.FindAllString(body, -1)
	f.forms = len(forms)
	if f.forms == 1 {
		assert.Contains(t, forms[0], `method="post"`)
		if m := relayActRe.FindStringSubmatch(forms[0]); m != nil {
			f.action = html.UnescapeString(m[1])
		}
	}
	for _, m := range relayInputRe.FindAllStringSubmatch(body, -1) {
		name := html.UnescapeString(m[1])
		_, dup := f.fields[name]
		assert.False(t, dup, "field %s rendered twice", name)
		f.fields[name] = html.UnescapeString(m[2])
	}
	return f
}

func assertRelaySecurityHeaders(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	h := w.Header()
	assert.Equal(t, "text/html; charset=utf-8", h.Get("Content-Type"))
	assert.Contains(t, h.Get("Cache-Control"), "no-store")
	assert.Equal(t, "DENY", h.Get("X-Frame-Options"))
	assert.Equal(t, "nosniff", h.Get("X-Content-Type-Options"))
	assert.Equal(t, "strict-origin-when-cross-origin", h.Get("Referrer-Policy"))
	csp := h.Get("Content-Security-Policy")
	assert.Contains(t, csp, "default-src 'none'")
	assert.Contains(t, csp, "frame-ancestors 'none'")
	assert.NotContains(t, csp, "unsafe-inline")
}

func TestEpayRelayGETAndPOSTRepostTheSignedOrderUnchanged(t *testing.T) {
	setupEpayRelayTest(t)
	r := epayRelayRouter()
	params := signedEpayOrder(t, nil)

	for name, w := range map[string]*httptest.ResponseRecorder{
		// What released tearoom builds do: Uri.replace(queryParameters:), space as '+'.
		"GET":          relayGET(r, formValues(params).Encode()),
		"GET with %20": relayGET(r, strings.ReplaceAll(formValues(params).Encode(), "+", "%20")),
		// What the web console's form does.
		"POST": relayPOST(r, formValues(params).Encode()),
	} {
		require.Equal(t, http.StatusOK, w.Code, name)
		assertRelaySecurityHeaders(t, w)
		f := parseRelayForm(t, w.Body.String())
		assert.Equal(t, 1, f.forms, name)
		assert.Equal(t, epayRelayTestSubmit, f.action, name)
		assert.Equal(t, params, f.fields, "%s: every value is forwarded byte for byte, nothing added", name)
		body := w.Body.String()
		assert.Contains(t, body, `<button type="submit">继续支付</button>`, "usable without JavaScript")
		assert.NotContains(t, body, "<script src", "no external scripts")
		// The CSP allows exactly the one inline script on the page.
		assert.Contains(t, body, "<script>"+epayRelayScript+"</script>")
		assert.Contains(t, w.Header().Get("Content-Security-Policy"), cspHash(epayRelayScript))
		assert.Contains(t, body, "<style>"+epayRelayStyle+"</style>")
	}
}

func TestEpayRelayForwardsOnlyKnownFieldsToTheConfiguredGateway(t *testing.T) {
	setupEpayRelayTest(t)
	r := epayRelayRouter()
	params := signedEpayOrder(t, nil)
	v := formValues(params)
	// Fields a caller might add to steer or extend the form.
	for _, extra := range []string{"action", "url", "gateway", "submit", "target", "device", "clientip", "param", "redirect"} {
		v.Set(extra, "https://evil.example/collect")
	}
	w := relayGET(r, v.Encode())
	require.Equal(t, http.StatusOK, w.Code)
	f := parseRelayForm(t, w.Body.String())
	assert.Equal(t, epayRelayTestSubmit, f.action)
	assert.Equal(t, params, f.fields)
	assert.NotContains(t, w.Body.String(), "evil.example")

	// The target follows PayAddress, never the request.
	operation_setting.PayAddress = "https://pay2.example.com/base"
	w = relayGET(r, formValues(signedEpayOrder(t, nil)).Encode())
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "https://pay2.example.com/base/api/pay/submit", parseRelayForm(t, w.Body.String()).action)
}

func TestEpayRelayEscapesValues(t *testing.T) {
	setupEpayRelayTest(t)
	r := epayRelayRouter()
	// A hostile product name, validly signed (only the site can do that, but
	// the page must stay inert whatever the value is).
	// ('&' and '=' are refused by the signer itself.)
	evil := `"><script>alert(1)</script><input name='x' value="<'>` + "\u2028 抹茶"
	params := signedEpayOrder(t, func(m map[string]string) { m["name"] = evil })
	for _, w := range []*httptest.ResponseRecorder{relayGET(r, formValues(params).Encode()), relayPOST(r, formValues(params).Encode())} {
		require.Equal(t, http.StatusOK, w.Code)
		body := w.Body.String()
		assert.NotContains(t, body, "<script>alert")
		assert.Equal(t, 1, strings.Count(body, "<script"), "only the page's own script")
		f := parseRelayForm(t, body)
		assert.Equal(t, evil, f.fields["name"], "escaped in HTML, unchanged after the browser decodes it")
		assert.Equal(t, params, f.fields)
	}
}

func TestEpayRelayRejectsAnythingButThisMerchantsSignedOrder(t *testing.T) {
	keys := setupEpayRelayTest(t)
	r := epayRelayRouter()
	good := signedEpayOrder(t, nil)

	clone := func(edit func(url.Values)) string {
		v := formValues(good)
		edit(v)
		return v.Encode()
	}
	// Another merchant id, correctly signed with our key.
	otherPid := map[string]string{}
	for k, v := range good {
		otherPid[k] = v
	}
	otherPid["pid"] = "9999"
	otherPid["sign"] = matchaEpaySign(t, keys.merchant, otherPid)

	cases := map[string]string{
		"amount changed after signing": clone(func(v url.Values) { v.Set("money", "0.01") }),
		"return_url changed":           clone(func(v url.Values) { v.Set("return_url", "https://evil.example/") }),
		"signed with another key":      clone(func(v url.Values) { v.Set("sign", matchaEpaySign(t, keys.platform, good)) }),
		"no signature":                 clone(func(v url.Values) { v.Del("sign") }),
		"declared as MD5":              clone(func(v url.Values) { v.Set("sign_type", "MD5") }),
		"duplicated field":             clone(func(v url.Values) { v.Add("money", "7.00") }),
		"no order number":              clone(func(v url.Values) { v.Del("out_trade_no") }),
		"another merchant":             formValues(otherPid).Encode(),
		"empty":                        "",
	}
	for name, q := range cases {
		for _, w := range []*httptest.ResponseRecorder{relayGET(r, q), relayPOST(r, q)} {
			assert.Equal(t, http.StatusBadRequest, w.Code, name)
			assert.Zero(t, parseRelayForm(t, w.Body.String()).forms, "%s: no form", name)
			assert.NotContains(t, w.Body.String(), "<script", name)
			assertRelaySecurityHeaders(t, w)
		}
	}

	// POST takes the body only; parameters in the query string do not count.
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, epayRelayPath+"?"+formValues(good).Encode(), nil)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusBadRequest, w.Code)

	// MD5 mode has no relay.
	operation_setting.GetPaymentSetting().EpaySignType = operation_setting.EpaySignTypeMD5
	operation_setting.EpayKey = "md5-key"
	w = relayGET(r, formValues(good).Encode())
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Zero(t, parseRelayForm(t, w.Body.String()).forms)
}

func TestEpayCheckoutForPicksTheRelayOnlyForAppsOnOwnDomains(t *testing.T) {
	setupEpayRelayTest(t)
	const gw = fakeEpayGatewayJumpURL
	call := func(host, ua string, headers map[string]string) string {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/user/pay", nil)
		c.Request.Host = host
		c.Request.Header.Set("User-Agent", ua)
		for k, v := range headers {
			c.Request.Header.Set(k, v)
		}
		payURL, data := epayCheckoutFor(c, "USR1NO1", gw, map[string]string{"from": "gateway"})
		if payURL == gw {
			assert.Equal(t, map[string]string{"from": "gateway"}, data, "what the gateway flow returned is untouched")
		} else {
			assert.Equal(t, gw, data["pay_url"])
			assert.NotContains(t, data, "from")
		}
		return payURL
	}
	const app = "MatchaTearoom/1.0"
	browser := "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/131.0 Safari/537.36"
	edge := map[string]string{"Cdn-Loop": "TencentEdgeOne; loops=2, cloudflare; loops=1"}

	assert.Equal(t, gw, call("router.example.com", browser, nil), "the web console goes to the gateway itself")
	assert.Equal(t, gw, call("router.example.com", browser, edge))
	assert.Equal(t, "https://router.example.com/api/user/epay/relay", call("router.example.com", app, nil))
	assert.Equal(t, "https://cn.example.com/api/user/epay/relay", call("router.example.com", app, edge), "mainland mirror")
	assert.Equal(t, "https://cn.example.com/api/user/epay/relay", call("cn.example.com", app, nil))
	assert.Equal(t, "https://router.example.com/api/user/epay/relay", call("router.example.com:443", app, nil))
	// A Host that is not ours never becomes the link.
	assert.Equal(t, "https://router.example.com/api/user/epay/relay", call("evil.example", app, nil))
	assert.Equal(t, "https://router.example.com/api/user/epay/relay", call("10.0.0.5:3000", app, map[string]string{"X-Forwarded-Host": "evil.example"}))

	t.Setenv(epayRelayEdgeOneURLEnv, "")
	assert.Equal(t, "https://router.example.com/api/user/epay/relay", call("router.example.com", app, edge), "no mirror configured")
	t.Setenv(epayRelayEdgeOneURLEnv, "http://cn.example.com")
	assert.Equal(t, "https://router.example.com/api/user/epay/relay", call("router.example.com", app, edge), "non-https mirror ignored")

	system_setting.ServerAddress = "http://localhost:3000"
	operation_setting.CustomCallbackAddress = ""
	t.Setenv(epayRelayEdgeOneURLEnv, "")
	assert.Equal(t, gw, call("localhost:3000", app, nil), "no https site address: keep the gateway URL")

	system_setting.ServerAddress = "https://router.example.com"
	operation_setting.GetPaymentSetting().EpaySignType = operation_setting.EpaySignTypeMD5
	assert.Equal(t, gw, call("router.example.com", app, nil), "MD5 mode unchanged")
}

// openLikeTheApps is what every released Matcha app does with an order answer
// before handing it to the system browser, in Dart:
//
//	base.replace(queryParameters: {...base.queryParameters, ...data})
//
// Uri.queryParameters keeps the last value of a repeated name and throws on a
// query that is not percent-encoded UTF-8. Uri.replace writes '+' for spaces,
// no '=' for empty values, and a bare '?' for an empty map.
func openLikeTheApps(rawURL string, data map[string]string) (string, error) {
	rest, fragment, hasFragment := strings.Cut(rawURL, "#")
	base, query, _ := strings.Cut(rest, "?")
	var names []string
	values := map[string]string{}
	set := func(name, value string) {
		if _, seen := values[name]; !seen {
			names = append(names, name)
		}
		values[name] = value
	}
	for _, pair := range strings.Split(query, "&") {
		rawName, rawValue, hasValue := strings.Cut(pair, "=")
		if !hasValue && rawName == "" {
			continue
		}
		name, err := url.QueryUnescape(rawName)
		if err != nil {
			return "", err
		}
		value, err := url.QueryUnescape(rawValue)
		if err != nil {
			return "", err
		}
		if !utf8.ValidString(name) || !utf8.ValidString(value) {
			return "", errors.New("FormatException: invalid UTF-8 in query")
		}
		set(name, value)
	}
	for name, value := range data {
		set(name, value)
	}
	pairs := make([]string, 0, len(names))
	for _, name := range names {
		pair := url.QueryEscape(name)
		if values[name] != "" {
			pair += "=" + url.QueryEscape(values[name])
		}
		pairs = append(pairs, pair)
	}
	opened := base + "?" + strings.Join(pairs, "&")
	if hasFragment {
		opened += "#" + fragment
	}
	return opened, nil
}

var relayLinkRe = regexp.MustCompile(`<a id="epay-relay" href="([^"]*)" data-to="([^"]*)">继续支付</a>`)

// Released apps rewrite the query of whatever url they are given, and the
// desktop app refuses any url but the relay. Whatever payment link the gateway
// returns, the browser must end up on exactly that link.
func TestAppsReachTheGatewaysPaymentLinkUnchanged(t *testing.T) {
	flows, keys, _ := epayOrderFlows(t)
	gateway := startFakeEpayGateway(t, keys)
	r := epayRelayRouter()
	links := map[string]string{
		"no query":              "https://cashier.example.com/pay/submit/2027010200001/",
		"repeated names":        "https://cashier.example.com/pay?item=1&item=2&t=3",
		"not UTF-8":             "https://cashier.example.com/pay?sitename=%CE%D2%B5%C4",
		"name without value":    "https://cashier.example.com/pay?a=&b&c=1",
		"lower-case escapes":    "https://cashier.example.com/pay?u=https%3a%2f%2fa.example%2fb",
		"unescaped punctuation": "https://cashier.example.com/pay?d=a/b:c,d;e@f'(g)*!$~",
		"plus and percent 20":   "https://cashier.example.com/pay?a=1+2&b=1%202&c=1%2B2",
		"signed link":           "https://cashier.example.com/pay?sign=aB%2B%2F3d==&z=1&a=2",
		"fragment":              "https://cashier.example.com/#/pay?id=1&id=2",
		"markup":                "https://cashier.example.com/pay?q=%22%3E%3Cscript%3E&r=\"><script>alert(1)</script>",
	}
	for name, link := range links {
		gateway.reply = func(w http.ResponseWriter, _ *http.Request) {
			gateway.answer(t, w, keys.platform, gateway.jump(link))
		}
		for _, flow := range []epayOrderFlow{flows[0], flows[2]} {
			if flow.name == "trial pack" && name != "repeated names" {
				continue // same code; an account gets five trial packs a day
			}
			direct, err := openLikeTheApps(link, nil)
			assert.True(t, err != nil || direct != link, "%s: an app would not open this link as it is", name)

			answer := flow.succeed(t, "MatchaTearoom/1.0")
			order := gateway.last(t)
			assert.Equal(t, order.Get("out_trade_no"), answer.Data["out_trade_no"], "the apps poll this order")
			assert.NotContains(t, answer.Data, "sign")
			for field, value := range answer.Data {
				assert.NotEqual(t, order.Get("sign"), value, field)
			}
			// The desktop app's guard: this site, https, the relay path, nothing else.
			assert.Equal(t, "https://router.example.com/api/user/epay/relay", answer.URL)

			opened, err := openLikeTheApps(answer.URL, answer.Data)
			require.NoError(t, err, name)
			u, err := url.Parse(opened)
			require.NoError(t, err)
			w := relayGET(r, u.RawQuery)
			require.Equal(t, http.StatusOK, w.Code, name)
			assertRelaySecurityHeaders(t, w)
			body := w.Body.String()
			found := relayLinkRe.FindStringSubmatch(body)
			require.NotNil(t, found, body)
			assert.Equal(t, link, html.UnescapeString(found[2]), "%s: the browser goes to exactly the gateway's link", name)
			assert.NotContains(t, found[1], "ZgotmplZ", "%s: usable without JavaScript", name)
			assert.Equal(t, 1, strings.Count(body, "<script"), name)
			assert.Contains(t, body, "<script>"+epayRelayLinkScript+"</script>")
			assert.Contains(t, epayRelayLinkScript, `getElementById("epay-relay").dataset.to`, "href is normalized, data-to is not")
			assert.Contains(t, w.Header().Get("Content-Security-Policy"), cspHash(epayRelayLinkScript))
			assert.Zero(t, parseRelayForm(t, body).forms)
			assert.NotContains(t, body, order.Get("sign"))
		}
	}
}

func TestEpayRelayFollowsOnlyLinksThisSiteIssued(t *testing.T) {
	setupEpayRelayTest(t)
	r := epayRelayRouter()
	const evil = "https://evil.example/"
	link := func(tradeNo, payURL string, expires time.Time) url.Values {
		deadline := strconv.FormatInt(expires.Unix(), 10)
		return url.Values{"out_trade_no": {tradeNo}, "pay_url": {payURL}, "expires": {deadline}, "ticket": {epayRelayTicket(tradeNo, payURL, deadline)}}
	}
	soon := time.Now().Add(time.Hour)
	require.Equal(t, http.StatusOK, relayGET(r, link("USR1", fakeEpayGatewayJumpURL, soon).Encode()).Code)

	edited := func(edit func(url.Values)) url.Values {
		v := link("USR1", fakeEpayGatewayJumpURL, soon)
		edit(v)
		return v
	}
	for name, tc := range map[string]struct {
		values url.Values
		code   int
	}{
		"another address": {edited(func(v url.Values) { v.Set("pay_url", evil) }), http.StatusBadRequest},
		"another order":   {edited(func(v url.Values) { v.Set("out_trade_no", "USR2") }), http.StatusBadRequest},
		"longer lifetime": {edited(func(v url.Values) { v.Set("expires", "9999999999") }), http.StatusBadRequest},
		"no ticket":       {edited(func(v url.Values) { v.Del("ticket") }), http.StatusBadRequest},
		"address only":    {url.Values{"pay_url": {evil}}, http.StatusBadRequest},
		"expired":         {link("USR1", fakeEpayGatewayJumpURL, time.Now().Add(-time.Second)), http.StatusGone},
	} {
		w := relayGET(r, tc.values.Encode())
		assert.Equal(t, tc.code, w.Code, name)
		assertRelaySecurityHeaders(t, w)
		for _, leaked := range []string{"evil.example", "cashier.example.com", "<script", "<a "} {
			assert.NotContains(t, w.Body.String(), leaked, name)
		}
		// A link is never accepted as a form.
		assert.Equal(t, http.StatusBadRequest, relayPOST(r, tc.values.Encode()).Code, name)
	}
}
