//go:build !community

package main

import (
	"github.com/ciphera/captcha/pkg/client"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

// newCaptchaClient is the captcha-backend client with its calls traced: each carries a traceparent
// header, so captcha-backend's server span can join a client span here (the service-graph edge).
// The vendored client's HTTPClient field is exported for exactly this; captcha-backend's own
// package is not this repo's to edit. Not a new dependency: otelhttp is already vendored for
// internal/relay's client.
//
// ⚠️ The edge does not form yet: the client's methods take no context (INFRA-98), so each call's
// span is a parentless CLIENT root, which pulse's sampler always drops (INFRA-77, internal/tracing's
// rootSampler). The header still goes out, marked unsampled, and captcha-backend decides afresh, so
// its server span names a parent that never reaches Tempo. Passing the request's context through
// (INFRA-98) makes the call a child span.
func newCaptchaClient(baseURL string) *client.Client {
	c := client.New(baseURL)
	traceCaptchaCalls(c)
	return c
}

// traceCaptchaCalls wraps the client's transport in otelhttp, unless it already is: captcha-backend's
// own pkg/client wraps its transport from INFRA-96 on, and this in-repo copy (ciphera-captcha/) may
// be re-synced to it, and two wraps would put two client spans on every captcha call.
func traceCaptchaCalls(c *client.Client) {
	if _, wrapped := c.HTTPClient.Transport.(*otelhttp.Transport); !wrapped {
		c.HTTPClient.Transport = otelhttp.NewTransport(c.HTTPClient.Transport)
	}
}
