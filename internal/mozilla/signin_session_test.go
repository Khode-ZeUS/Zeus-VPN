package mozilla

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The loopback transport exercises the production client factory, CAPTCHA,
// cookies and separate UI calls without accounts or external requests.
func TestInteractiveSignInKeepsTunnelAndCookiesAcrossSteps(t *testing.T) {
	session := strings.Repeat("ab", 32)
	prompts, logins, verified, exchanged := 0, 0, false, false
	const prefix = "/_fs-ch-Session"
	const cookieName = "session-clearance"
	oldUA := firefoxUserAgent()
	var flowUA string
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if flowUA == "" {
			flowUA = r.Header.Get("User-Agent")
		}
		if r.Header.Get("User-Agent") != flowUA {
			t.Error("user agent changed during verification")
		}
		hasCookie := false
		if _, err := r.Cookie(cookieName); err == nil {
			hasCookie = true
		}
		switch r.URL.Path {
		case "/v1/account/login":
			logins++
			if !hasCookie {
				w.WriteHeader(406)
				return
			}
			fmt.Fprintf(w, `{"sessionToken":%q,"verified":false,"verificationMethod":"email-otp"}`, session)
		case "/":
			if r.Host == "api.accounts.firefox.com" || hasCookie {
				io.WriteString(w, "normal page")
				return
			}
			io.WriteString(w, "Client Challenge "+prefix)
		case prefix + "/script.js":
			if r.Referer() != "https://accounts.firefox.com/" || r.Header.Get("Accept") != "*/*" {
				t.Error("script request lost its browser referrer or Accept header")
			}
			io.WriteString(w, `init([{"ty":"captcha","data":{"image_b64":"data:image/png;base64,AAAA"}}],"fixture-token","/_fs-ch-Session");`)
		case prefix + "/fst-post-back":
			http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "fixture", Domain: "firefox.com", Path: "/", Secure: true})
			io.WriteString(w, `{"status":"success"}`)
		case "/v1/session/verify_code":
			if !hasCookie {
				t.Error("email verification lost the challenge cookie")
			}
			verified = true
			io.WriteString(w, "{}")
		case "/v1/oauth/token":
			if !hasCookie {
				t.Error("OAuth exchange lost the challenge cookie")
			}
			exchanged = true
			io.WriteString(w, `{"access_token":"fixture-access","refresh_token":"fixture-refresh"}`)
		default:
			t.Errorf("unexpected fixture request %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer fixture.Close()
	transport := &http.Transport{DialTLSContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", fixture.Listener.Addr().String())
	}}
	defer transport.CloseIdleConnections()
	originalTunnel := tunnelTransport.Swap(&relayHTTPTransport{firefox: firefoxTransport{h1: transport}})
	blockedRoute := func(context.Context, string, string) (net.Conn, error) {
		t.Error("sign-in bypassed the active VPN for a different route")
		return nil, firefoxConnectError{errors.New("external network disabled in fixture")}
	}
	workerTLS := newFirefoxTransport(blockedRoute)
	defer workerTLS.closeIdle()
	workerHTTP := &http.Transport{DialTLSContext: blockedRoute}
	defer workerHTTP.CloseIdleConnections()
	originalRelay := relayTransport.Swap(&relayHTTPTransport{Transport: workerHTTP, firefox: workerTLS})
	originalHTTP := firefoxHTTPRelay.Swap(&firefoxRelayTransport{
		endpoint: *mustURL("https://worker.example.invalid/managed/fxa"), transport: workerHTTP,
	})
	originalDirect := firefoxSignInDirect
	firefoxSignInDirect = &http.Transport{DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
		t.Error("interactive sign-in bypassed the working VPN")
		return nil, firefoxConnectError{errors.New("external network disabled in fixture")}
	}}
	defer func() {
		tunnelTransport.Store(originalTunnel)
		relayTransport.Store(originalRelay)
		firefoxHTTPRelay.Store(originalHTTP)
		firefoxSignInDirect = originalDirect
		firefoxUA.Store(oldUA)
	}()
	base := WithCaptchaPrompt(context.Background(), func(context.Context, string) (string, error) {
		prompts++
		firefoxUA.Store("different-background-user-agent")
		return "abcd", nil
	})
	first, cancel := context.WithCancel(base)
	response, err := LoginContext(first, "fixture@example.invalid", "fixture-password", "")
	cancel()
	if err != nil || response == nil {
		t.Fatalf("password/CAPTCHA step: %v", err)
	}
	if SignInRouteName(base) != "active VPN" {
		t.Fatal("sign-in did not choose the live tunnel")
	}
	if err := VerifySessionContext(base, session, "123456"); err != nil {
		t.Fatal(err)
	}
	token, err := OAuthTokenContext(base, session)
	if err != nil || token.AccessToken != "fixture-access" || prompts != 1 || logins != 2 || !verified || !exchanged {
		t.Fatalf("multi-step sign-in did not finish: err=%v prompts=%d logins=%d", err, prompts, logins)
	}
}
