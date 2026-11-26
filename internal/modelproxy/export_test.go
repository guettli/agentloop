package modelproxy

import "net/http"

// SetTransport points the proxy at a test upstream's TLS client.
func SetTransport(h http.Handler, rt http.RoundTripper) {
	h.(*handler).proxy.Transport = rt
}
