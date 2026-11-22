package gateway

import "net/http"

// WrapTransport lets a test observe every upstream attempt g makes.
func WrapTransport(g *Gateway, wrap func(http.RoundTripper) http.RoundTripper) {
	g.client.Transport = wrap(g.client.Transport)
}
