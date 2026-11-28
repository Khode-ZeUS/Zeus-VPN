//go:build e2e

package mozilla

import (
	"context"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"testing"
	"time"

	"zeusvpn/internal/netx"
	"zeusvpn/internal/store"
)

// Public challenge diagnostics only: no login, password, or saved account.
func TestPublicChallengeRoutes(t *testing.T) {
	relay, err := netx.NewManagedRelay(store.ManagedRelayURL)
	if err != nil {
		t.Fatal(err)
	}
	workerFetch := &firefoxRelayTransport{endpoint: relay.FirefoxAccountsEndpoint(), transport: relay.FirefoxAccountsTransport()}

	defer workerFetch.transport.CloseIdleConnections()

	routes := []struct {
		name string
		rt   http.RoundTripper
	}{
		{"app sign-in route", &firefoxSignInRoute{direct: firefoxSignInDirect, relay: workerFetch}},
	}
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
			defer cancel()
			ctx = WithCaptchaPrompt(ctx, func(context.Context, string) (string, error) {
				t.Log("image CAPTCHA reached; no answer submitted")
				return "", ErrInteractiveChallenge
			})
			jar, _ := cookiejar.New(nil)
			rt := loginRoundTripper(func(req *http.Request) (*http.Response, error) {
				started := time.Now()
				response, err := route.rt.RoundTrip(req)
				status := 0
				if response != nil {
					status = response.StatusCode
				}
				// Never log bodies, cookies, query strings, or challenge tokens.
				t.Logf("%s %s%s status=%d elapsed=%s error=%v", req.Method, req.URL.Hostname(), req.URL.Path, status, time.Since(started).Round(time.Millisecond), err != nil)
				return response, err
			})
			client := &http.Client{Transport: rt, Jar: jar, Timeout: 30 * time.Second}
			err := solveOnHost(ctx, client, fxaSiteHost)
			switch {
			case err == nil:
				t.Log("challenge accepted")
			case errors.Is(err, ErrInteractiveChallenge):
				t.Log("waiting for a person to answer the image")
			case errors.Is(err, errNoChallenge):
				t.Log("normal sign-in page served without a challenge")
			default:
				t.Errorf("public challenge failed: %v", err)
			}
		})
	}
}
