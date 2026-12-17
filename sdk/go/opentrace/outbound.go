package opentrace

import (
	"net/http"
	"strings"
	"time"
)

// Transport wraps an http.RoundTripper (nil means http.DefaultTransport) so
// outbound calls made with a request or job context are recorded on that row
// (method, host, status, duration) and carry a W3C traceparent header, which
// links the trace across services that also run OpenTrace.
//
//	client := &http.Client{Transport: ot.Transport(nil)}
//	req, _ := http.NewRequestWithContext(r.Context(), "GET", url, nil)
func (c *Client) Transport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &transport{base: base}
}

type transport struct {
	base http.RoundTripper
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	info := infoFrom(req.Context())
	if info == nil {
		return t.base.RoundTrip(req)
	}
	if req.Header.Get("Traceparent") == "" {
		req = req.Clone(req.Context())
		req.Header.Set("Traceparent", "00-"+info.traceID+"-"+randomHex(8)+"-01")
	}
	start := time.Now()
	resp, err := t.base.RoundTrip(req)
	ms := float64(time.Since(start).Microseconds()) / 1000

	call := map[string]any{
		"method":      req.Method,
		"url":         redactURL(req),
		"host":        req.URL.Host,
		"duration_ms": round2(ms),
	}
	if vendor := vendorFor(req.URL.Hostname()); vendor != "" {
		call["vendor"] = vendor
	}
	if err != nil {
		call["error"] = err.Error()
	} else {
		call["status"] = resp.StatusCode
	}
	info.addHTTPCall(call, ms)
	return resp, err
}

// redactURL drops the query string and credentials, which routinely carry
// tokens and personal data.
func redactURL(req *http.Request) string {
	return req.URL.Scheme + "://" + req.URL.Host + req.URL.Path
}

var vendorHosts = map[string]string{
	"api.stripe.com":                    "stripe",
	"api.openai.com":                    "openai",
	"api.anthropic.com":                 "anthropic",
	"generativelanguage.googleapis.com": "google",
	"api.github.com":                    "github",
	"api.twilio.com":                    "twilio",
	"api.sendgrid.com":                  "sendgrid",
	"slack.com":                         "slack",
	"hooks.slack.com":                   "slack",
}

func vendorFor(host string) string {
	if v, ok := vendorHosts[host]; ok {
		return v
	}
	for h, v := range vendorHosts {
		if strings.HasSuffix(host, "."+h) {
			return v
		}
	}
	return ""
}
