package mozilla

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func recoveryClient(t *testing.T, send loginRoundTripper) {
	t.Helper()
	client := Client()
	original, jar := client.Transport, client.Jar
	client.Transport = send
	client.Jar = nil
	t.Cleanup(func() { client.Transport, client.Jar = original, jar })
}

func recoveryResponse(status int, data any) *http.Response {
	body, _ := json.Marshal(data)
	return &http.Response{StatusCode: status, Header: make(http.Header),
		Body: io.NopCloser(strings.NewReader(string(body)))}
}

func TestLoginCorrectsEmailCaseBeforeDerivingPassword(t *testing.T) {
	calls := 0
	recoveryClient(t, func(req *http.Request) (*http.Response, error) {
		calls++
		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if calls == 1 {
			return recoveryResponse(400, map[string]any{"errno": 120, "email": "Account@example.invalid"}), nil
		}
		if body["email"] != "Account@example.invalid" ||
			body["originalLoginEmail"] != "account@example.invalid" ||
			body["authPW"] != deriveAuthPW("Account@example.invalid", "test-password") {
			t.Fatal("canonical email and derived password were not used")
		}
		return recoveryResponse(200, map[string]any{"verified": true, "sessionToken": strings.Repeat("ab", 32)}), nil
	})
	response, err := Login("account@example.invalid", "test-password", "")
	if err != nil || response.Email != "Account@example.invalid" || calls != 2 {
		t.Fatalf("canonical sign-in failed: response=%v err=%v calls=%d", response, err, calls)
	}
}

func TestCodeGrantUsesMozillaOAuthEndpoint(t *testing.T) {
	var challenge string
	exchanged := false
	recoveryClient(t, func(req *http.Request) (*http.Response, error) {
		var body map[string]string
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		switch req.URL.Hostname() {
		case "api.accounts.firefox.com":
			if req.URL.Path != "/v1/oauth/authorization" || !strings.HasPrefix(req.Header.Get("Authorization"), "Hawk ") {
				t.Fatal("authorization code request lost its authenticated session")
			}
			challenge = body["code_challenge"]
			return recoveryResponse(200, map[string]string{"code": "one-time-code", "state": body["state"]}), nil
		case "oauth.accounts.firefox.com":
			sum := sha256.Sum256([]byte(body["code_verifier"]))
			if req.URL.Path != "/v1/token" || body["code"] != "one-time-code" ||
				body["grant_type"] != "authorization_code" ||
				challenge != base64.RawURLEncoding.EncodeToString(sum[:]) ||
				req.Header.Get("Authorization") != "" ||
				req.Header.Get("Accept-Encoding") != "identity" ||
				req.Header.Get("Sec-Fetch-Mode") != "no-cors" {
				t.Fatal("OAuth service did not get the correct code grant and PKCE verifier")
			}
			exchanged = true
			return recoveryResponse(200, map[string]string{"access_token": "test-access"}), nil
		default:
			t.Fatalf("unexpected external host %s", req.URL.Host)
			return nil, nil
		}
	})
	token, err := oauthTokenViaCode(context.Background(), strings.Repeat("ab", 32))
	if err != nil || token.AccessToken != "test-access" || !exchanged {
		t.Fatalf("code exchange failed: %v", err)
	}
}

func TestRefreshRecoversFromAPI406AtOAuthEndpoint(t *testing.T) {
	recovered := false
	recoveryClient(t, func(req *http.Request) (*http.Response, error) {
		if req.URL.Hostname() == "oauth.accounts.firefox.com" {
			if req.URL.Path != "/v1/token" {
				t.Fatal("unexpected OAuth endpoint")
			}
			var body map[string]string
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body["refresh_token"] != "test-refresh" {
				t.Fatal("refresh token body was not preserved")
			}
			recovered = true
			return recoveryResponse(200, map[string]string{"access_token": "test-access"}), nil
		}
		return recoveryResponse(406, map[string]string{}), nil
	})
	token, err := RefreshToken("test-refresh")
	if err != nil || token.AccessToken != "test-access" || token.RefreshToken != "test-refresh" || !recovered {
		t.Fatalf("refresh did not recover: %v", err)
	}
}

func TestTemporaryRefusalsDoNotInvalidateAccounts(t *testing.T) {
	for _, status := range []int{403, 406, 429, 451, 500, 503} {
		if (&FxaError{Status: status}).InvalidSession() {
			t.Fatalf("temporary HTTP %d invalidated the account", status)
		}
	}
	if !(&FxaError{Status: 401}).InvalidSession() || !(&FxaError{Status: 400, Errno: 110}).InvalidSession() {
		t.Fatal("invalid tokens were not recognized")
	}
}

func TestCachedBootstrapWinnerStillTriesLiveSource(t *testing.T) {
	for _, saved := range []string{"cache", "builtin"} {
		b, calls, _ := fakeBootstrap(t, "net1", nil)
		b.mem.LastGood = saved
		list, reports, err := b.ServerList()
		if err != nil || list[0].Code != "LI" || len(reports) != 1 || reports[0].Path != "direct" || calls["cache"] != 0 {
			t.Fatalf("saved %s bypassed the live list: reports=%v err=%v", saved, reports, err)
		}
	}
}

func TestServerWithoutPortUsesHTTPSDefault(t *testing.T) {
	for _, server := range []Server{
		{Hostname: "proxy.example.invalid"},
		{Hostname: "proxy.example.invalid", Protocols: []Protocol{{Name: "connect"}}},
	} {
		host, port, ok := server.connectTarget()
		if !ok || host != "proxy.example.invalid" || port != 443 {
			t.Fatalf("bad default endpoint: %s:%d (%v)", host, port, ok)
		}
	}
}
