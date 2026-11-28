package mozilla

import (
	"bytes"
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"zeusvpn/internal/netdiag"
)

const (
	fxaAuthServer        = "https://api.accounts.firefox.com/v1"
	fxaOAuthTokenURL     = "https://oauth.accounts.firefox.com/v1/token"
	fxaProfileURL        = "https://profile.accounts.firefox.com/v1/profile"
	firefoxClientID      = "5882386c6d801776"
	oauthScope           = "profile https://identity.mozilla.com/apps/vpn"
	protocolVersion      = "identity.mozilla.com/picl/v1/"
	maxChallengeAttempts = 5

	// firefoxDefaultUA is the User-Agent of desktop Firefox, which
	// Firefox's built-in VPN sends with every Firefox Accounts request.
	// The edge block follows the client fingerprint: the old MozillaVPN UA
	// is refused, the browser-grade one passes. The version is refreshed
	// from Mozilla's product details (RefreshFirefoxVersion) so it never
	// falls far behind.
	firefoxDefaultUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:158.0) Gecko/20100101 Firefox/158.0"

	ErrnoAccountUnknown    = 102
	ErrnoIncorrectPassword = 103
	ErrnoInvalidParameter  = 107
	ErrnoRequestBlocked    = 125
	ErrnoInvalidUnblock    = 127
	ErrnoInvalidVerifyCode = 183
)

// FxaError is an error payload returned by Firefox Accounts.
type FxaError struct {
	Message string
	Errno   int
	Status  int
	Email   string
	Cause   error
}

// InvalidSession excludes edge blocks, rate limits and regional refusals.
func (e *FxaError) InvalidSession() bool {
	return e.Status == http.StatusUnauthorized || e.Errno == 110 ||
		(e.Status == http.StatusBadRequest && strings.Contains(strings.ToLower(e.Message), "invalid refresh token"))
}

func (e *FxaError) Unwrap() error { return e.Cause }

func (e *FxaError) Error() string {
	switch e.Errno {
	case ErrnoAccountUnknown:
		return "No Firefox account exists for this email."
	case ErrnoIncorrectPassword:
		return "Incorrect password."
	case ErrnoInvalidUnblock:
		return "Invalid unblock code."
	case ErrnoInvalidVerifyCode:
		return "Invalid or expired verification code."
	}
	return e.Message
}

type LoginResponse struct {
	Email              string
	UID                string
	SessionToken       string
	Verified           bool
	VerificationMethod string
}

type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
}

func hkdfSHA256(secret []byte, info string, n int) []byte {
	out, err := hkdf.Key(sha256.New, secret, make([]byte, 32), info, n)
	if err != nil {
		panic(err)
	}
	return out
}

func deriveAuthPW(email, password string) string {
	quick, err := pbkdf2.Key(sha256.New, password, []byte(protocolVersion+"quickStretch:"+email), 1000, 32)
	if err != nil {
		panic(err)
	}
	return hex.EncodeToString(hkdfSHA256(quick, protocolVersion+"authPW", 32))
}

func hawkHeader(method string, u *url.URL, sessionTokenHex string, body []byte) (string, error) {
	raw, err := hex.DecodeString(sessionTokenHex)
	if err != nil {
		return "", fmt.Errorf("malformed session token: %w", err)
	}
	expanded := hkdfSHA256(raw, protocolVersion+"sessionToken", 64)
	tokenID, key := hex.EncodeToString(expanded[:32]), expanded[32:]

	ts := strconv.FormatInt(time.Now().Unix(), 10)
	nb := make([]byte, 6)
	rand.Read(nb)
	nonce := base64.RawURLEncoding.EncodeToString(nb)
	port := u.Port()
	if port == "" {
		port = "443"
	}
	var payloadHash string
	if len(body) > 0 {
		h := sha256.New()
		h.Write([]byte("hawk.1.payload\napplication/json\n"))
		h.Write(body)
		h.Write([]byte("\n"))
		payloadHash = base64.StdEncoding.EncodeToString(h.Sum(nil))
	}
	normalized := strings.Join([]string{"hawk.1.header", ts, nonce, strings.ToUpper(method), u.RequestURI(), u.Hostname(), port, payloadHash, "", ""}, "\n")
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(normalized))
	header := fmt.Sprintf(`Hawk id="%s", ts="%s", nonce="%s", mac="%s"`, tokenID, ts, nonce, base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	if payloadHash != "" {
		header += fmt.Sprintf(`, hash="%s"`, payloadHash)
	}
	return header, nil
}

var firefoxUA atomic.Value // string

func init() { firefoxUA.Store(firefoxDefaultUA) }

// firefoxUserAgent is the desktop Firefox User-Agent the FxA requests and
// the challenge solver send.
func firefoxUserAgent() string {
	if v := firefoxUA.Load(); v != nil {
		return v.(string)
	}
	return firefoxDefaultUA
}

// RefreshFirefoxVersion updates the User-Agent to Mozilla's current Firefox
// release (product details), best effort and silent on failure.
func RefreshFirefoxVersion() {
	req, _ := http.NewRequest("GET", "https://product-details.mozilla.org/1.0/firefox_versions.json", nil)
	req.Header.Set("Accept", "application/json")
	client := &http.Client{Timeout: 8 * time.Second}
	if relay := relayTransport.Load(); relay != nil {
		client.Transport = relay
	}
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	var out struct {
		LATEST_FIREFOX_VERSION string `json:"LATEST_FIREFOX_VERSION"`
	}
	if json.NewDecoder(resp.Body).Decode(&out) != nil {
		return
	}
	v := strings.TrimSpace(out.LATEST_FIREFOX_VERSION)
	if v == "" || strings.Trim(v, "0123456789.") != "" {
		return
	}
	firefoxUA.Store(fmt.Sprintf("Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:%s) Gecko/20100101 Firefox/%s", v, v))
}

// fxaDo sends an FxA request as desktop Firefox would, solving Fastly's
// challenge on HTTP 406. Requests tied to a native sign-in session use
// Hawk, including when the session is still waiting for an email code.
func fxaDo(method, path, sessionToken string, payload any) (map[string]any, error) {
	return fxaDoContext(context.Background(), method, path, sessionToken, payload)
}

func fxaDoContext(ctx context.Context, method, path, sessionToken string, payload any) (map[string]any, error) {
	return fxaDoURLContext(ctx, method, fxaAuthServer+path, sessionToken, payload)
}

func fxaDoURLContext(ctx context.Context, method, target, sessionToken string, payload any) (map[string]any, error) {
	c := firefoxAccountsClient(ctx)
	u := mustURL(target)
	path := strings.TrimPrefix(u.Path, "/v1")
	var body []byte
	if payload != nil {
		body, _ = json.Marshal(payload)
	}
	var resp *http.Response
	var respBody []byte
	var lastNetErr error
	triedHTTP2 := false
	for attempt := 0; attempt < maxChallengeAttempts; attempt++ {
		req, _ := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", signInUserAgent(ctx))
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Accept-Encoding", "identity")
		if strings.Contains(path, "oauth") || u.Hostname() == "oauth.accounts.firefox.com" {
			applyOAuthHeaders(req.Header)
		}
		if sessionToken != "" {
			header, err := hawkHeader(method, u, sessionToken, body)
			if err != nil {
				return nil, err
			}
			req.Header.Set("Authorization", header)
		}
		var err error
		httpStart := time.Now()
		resp, err = c.Do(req)
		if err != nil {
			_, interactiveRoute := c.Transport.(*firefoxSignInRoute)
			if req.Context().Err() != nil || (interactiveRoute && method == http.MethodPost) {
				return nil, fmt.Errorf("could not reach Firefox Accounts: %w", err)
			}
			// A transient network cut (handshake timeout, reset): drop the
			// pooled connections and send the request again — the loop
			// rebuilds it (and the Hawk header) each round, and the
			// transport retries a cut handshake fragmented.
			code, detail := netdiag.Classify(err)
			netdiag.Report(path, netdiag.HTTP, code, detail, time.Since(httpStart))
			lastNetErr = err
			resp, respBody = nil, nil
			ResetConnections()
			time.Sleep(700 * time.Millisecond)
			continue
		}
		respBody = readBody(resp, 1<<20)
		resp.Body.Close()
		switch {
		case resp.StatusCode == 406:
			netdiag.Report(path, netdiag.HTTP, netdiag.HTTPBlocked, errorSnippet(respBody), time.Since(httpStart))
		case resp.StatusCode >= 400:
			netdiag.Report(path, netdiag.HTTP, fmt.Sprintf("HTTP_%d", resp.StatusCode), errorSnippet(respBody), time.Since(httpStart))
		default:
			netdiag.Report(path, netdiag.HTTP, netdiag.OK, "", time.Since(httpStart))
		}
		if resp.StatusCode != 406 {
			break
		}
		if path == "/oauth/token" && !triedHTTP2 {
			triedHTTP2 = true
			if h2 := firefoxAccountsHTTP2(c); h2 != nil {
				again, _ := replayable(req)
				if alternate, err := h2.Do(again); err == nil {
					data := readBody(alternate, 1<<20)
					alternate.Body.Close()
					if alternate.StatusCode < 500 && alternate.StatusCode != http.StatusNotAcceptable {
						resp, respBody = alternate, data
						break
					}
				}
			}
		}
		// Solve on every 406, bare or not: the API host usually serves no
		// challenge page at all — the needed cookie (Domain=firefox.com) is
		// earned from the site host, and the solver handles both.
		if err := solveFastlyChallenge(ctx, c); err != nil {
			if errors.Is(err, errNoChallenge) && !strings.Contains(string(respBody), "_fs-ch-") {
				// Neither host served a challenge and the block came bare:
				// the network path itself is refused; solving cannot help.
				break
			}
			return nil, &FxaError{Status: http.StatusNotAcceptable, Message: "Mozilla anti-bot check failed: " + err.Error(), Cause: err}
		}
	}
	if resp == nil {
		return nil, fmt.Errorf("could not reach Firefox Accounts: %w", lastNetErr)
	}
	if resp.StatusCode == 406 {
		return nil, &FxaError{
			Message: "Mozilla's edge refused this sign-in from your network. Connect any other VPN or proxy tool (its proxy is picked up automatically), or use a different network, then try again.",
			Status:  406,
		}
	}
	if resp.StatusCode >= 400 {
		var e struct {
			Email   string `json:"email"`
			Errno   int    `json:"errno"`
			Message string `json:"message"`
		}
		json.Unmarshal(respBody, &e)
		msg := e.Message
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, errorSnippet(respBody))
		}
		return nil, &FxaError{Message: msg, Errno: e.Errno, Status: resp.StatusCode, Email: e.Email}
	}
	out := map[string]any{}
	if len(respBody) > 0 {
		if err := json.Unmarshal(respBody, &out); err != nil {
			return nil, fmt.Errorf("bad FxA response: %w", err)
		}
	}
	return out, nil
}

func asString(m map[string]any, k string) string { s, _ := m[k].(string); return s }

// Login signs in with the onepw protocol. unblockCode is only needed after
// FxA rejected a previous attempt with ErrnoRequestBlocked.
func Login(email, password, unblockCode string) (*LoginResponse, error) {
	return LoginContext(context.Background(), email, password, unblockCode)
}

func LoginContext(ctx context.Context, email, password, unblockCode string) (*LoginResponse, error) {
	response, err := loginWithEmail(ctx, email, "", password, unblockCode)
	var fe *FxaError
	if errors.As(err, &fe) && fe.Errno == 120 && fe.Email != email && strings.EqualFold(fe.Email, email) {
		canonical := fe.Email
		response, err = loginWithEmail(ctx, canonical, email, password, unblockCode)
		if errors.As(err, &fe) {
			fe.Email = canonical
		}
	}
	return response, err
}

func loginWithEmail(ctx context.Context, email, originalEmail, password, unblockCode string) (*LoginResponse, error) {
	body := map[string]any{
		"email": email, "authPW": deriveAuthPW(email, password),
		"verificationMethod": "email-otp", "sendSigninVerificationEmail": true,
	}
	if originalEmail != "" {
		body["originalLoginEmail"] = originalEmail
	}
	if unblockCode != "" {
		body["unblockCode"] = unblockCode
	}
	data, err := fxaDoContext(ctx, "POST", "/account/login", "", body)
	if fe, ok := err.(*FxaError); ok && fe.Errno == ErrnoInvalidParameter {
		delete(body, "verificationMethod")
		delete(body, "sendSigninVerificationEmail")
		data, err = fxaDoContext(ctx, "POST", "/account/login", "", body)
	}
	if err != nil {
		return nil, err
	}
	verified, _ := data["verified"].(bool)
	session := asString(data, "sessionToken")
	if decoded, err := hex.DecodeString(session); err != nil || len(decoded) != 32 {
		return nil, errors.New("Firefox Accounts did not return a valid sign-in session")
	}
	return &LoginResponse{
		Email:              email,
		UID:                asString(data, "uid"),
		SessionToken:       session,
		Verified:           verified,
		VerificationMethod: asString(data, "verificationMethod"),
	}, nil
}

func SendUnblockCode(ctx context.Context, email string) error {
	_, err := fxaDoContext(ctx, "POST", "/account/login/send_unblock_code", "", map[string]any{"email": email})
	return err
}

func VerifySession(sessionToken, code string) error {
	return VerifySessionContext(context.Background(), sessionToken, code)
}

func VerifySessionContext(ctx context.Context, sessionToken, code string) error {
	_, err := fxaDoContext(ctx, "POST", "/session/verify_code", sessionToken, map[string]any{"code": code})
	return err
}

func VerifyAuthenticator(ctx context.Context, sessionToken, code string) error {
	data, err := fxaDoContext(ctx, "POST", "/session/verify/totp", sessionToken, map[string]any{"code": code})
	if err != nil {
		return err
	}
	if data["success"] != true {
		return errors.New("invalid or expired authenticator code")
	}
	return nil
}

func SessionVerified(ctx context.Context, sessionToken string) (bool, error) {
	data, err := fxaDoContext(ctx, "GET", "/recovery_email/status", sessionToken, nil)
	if err != nil {
		return false, err
	}
	verified, ok := data["verified"].(bool)
	if !ok {
		return false, errors.New("Firefox Accounts did not return a session verification status")
	}
	return verified, nil
}

func OAuthToken(sessionToken string) (*TokenResponse, error) {
	return OAuthTokenContext(context.Background(), sessionToken)
}

func OAuthTokenContext(ctx context.Context, sessionToken string) (*TokenResponse, error) {
	data, err := fxaDoContext(ctx, "POST", "/oauth/token", sessionToken, map[string]any{
		"client_id": firefoxClientID, "grant_type": "fxa-credentials", "scope": oauthScope, "access_type": "offline",
	})
	if err != nil {
		if errors.Is(err, ErrInteractiveChallenge) || ctx.Err() != nil {
			return nil, err
		}
		// The edge refuses the direct session-to-token exchange on some
		// networks: FxA's session-authenticated authorization-code grant
		// (PKCE) goes through where the fxa-credentials grant does not.
		if t, cerr := oauthTokenViaCode(ctx, sessionToken); cerr == nil {
			return t, nil
		}
		return nil, err
	}
	return tokenFrom(data, ""), nil
}

// oauthAuthorizationViaSession requests an OAuth authorization code with
// the session token itself (Hawk-signed) — FxA's session-authenticated
// code grant — and returns the code with its PKCE verifier. It goes
// through the same 406/challenge handling as every FxA request.
func oauthAuthorizationViaSession(ctx context.Context, sessionToken string) (string, string, error) {
	verifierBytes := make([]byte, 32)
	if _, err := rand.Read(verifierBytes); err != nil {
		return "", "", fmt.Errorf("generating the code verifier: %w", err)
	}
	verifier := base64.RawURLEncoding.EncodeToString(verifierBytes)
	sum := sha256.Sum256([]byte(verifier))
	stateBytes := make([]byte, 16)
	if _, err := rand.Read(stateBytes); err != nil {
		return "", "", err
	}
	state := hex.EncodeToString(stateBytes)
	body, _ := json.Marshal(map[string]any{
		"client_id": firefoxClientID, "response_type": "code", "scope": oauthScope,
		"state": state, "access_type": "offline",
		"code_challenge":        base64.RawURLEncoding.EncodeToString(sum[:]),
		"code_challenge_method": "S256",
	})
	u := mustURL(fxaAuthServer + "/oauth/authorization")
	c := firefoxAccountsClient(ctx)
	var resp *http.Response
	var respBody []byte
	var lastNetErr error
	for attempt := 0; attempt < maxChallengeAttempts; attempt++ {
		req, _ := http.NewRequestWithContext(ctx, "POST", u.String(), bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", signInUserAgent(ctx))
		req.Header.Set("Accept", "application/json")
		applyOAuthHeaders(req.Header)
		h, herr := hawkHeader("POST", u, sessionToken, body)
		if herr != nil {
			return "", "", herr
		}
		req.Header.Set("Authorization", h)
		var err error
		resp, err = c.Do(req)
		if err != nil {
			_, interactiveRoute := c.Transport.(*firefoxSignInRoute)
			if req.Context().Err() != nil || interactiveRoute {
				return "", "", fmt.Errorf("could not reach Firefox Accounts: %w", err)
			}
			// Transient network cut: fresh connections and try again.
			lastNetErr = err
			resp, respBody = nil, nil
			ResetConnections()
			time.Sleep(700 * time.Millisecond)
			continue
		}
		respBody = readBody(resp, 16<<10)
		resp.Body.Close()
		if resp.StatusCode != 406 {
			break
		}
		if err := solveFastlyChallenge(ctx, c); err != nil {
			if errors.Is(err, errNoChallenge) && !strings.Contains(string(respBody), "_fs-ch-") {
				break
			}
			return "", "", fmt.Errorf("Mozilla anti-bot check failed: %w", err)
		}
	}
	if resp == nil {
		if lastNetErr == nil {
			lastNetErr = errors.New("no response")
		}
		return "", "", fmt.Errorf("could not reach Firefox Accounts: %w", lastNetErr)
	}
	if resp.StatusCode != 200 {
		return "", "", &FxaError{Message: fmt.Sprintf("OAuth authorization: HTTP %d", resp.StatusCode), Status: resp.StatusCode}
	}
	var out struct {
		Code  string `json:"code"`
		State string `json:"state"`
	}
	if json.Unmarshal(respBody, &out) != nil || out.Code == "" || out.State != state {
		return "", "", errors.New("invalid OAuth authorization response")
	}
	return out.Code, verifier, nil
}

// OAuthTokenViaCode exchanges the session for tokens through the
// authorization-code grant with PKCE — the path that goes through where
// the direct fxa-credentials exchange is refused at the edge.
func oauthTokenViaCode(ctx context.Context, sessionToken string) (*TokenResponse, error) {
	code, verifier, err := oauthAuthorizationViaSession(ctx, sessionToken)
	if err != nil {
		return nil, err
	}
	data, err := fxaDoURLContext(ctx, "POST", fxaOAuthTokenURL, "", map[string]any{
		"client_id": firefoxClientID, "grant_type": "authorization_code",
		"code": code, "code_verifier": verifier,
	})
	if err != nil {
		return nil, err
	}
	return tokenFrom(data, ""), nil
}

// ProbeContentServer checks whether the sign-in page is reachable on the
// current network path (the webview loading the page sees the same result).
func ProbeContentServer(ctx context.Context) error {
	req, _ := http.NewRequestWithContext(ctx, "GET", "https://accounts.firefox.com/", nil)
	applyHeaders(req.Header)
	resp, err := Client().Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// CompleteWebLogin turns a session token handed over by the FxA web login
// page into OAuth tokens. The fxa-credentials grant runs on /oauth/token,
// which — unlike the password-login route — is not edge-blocked. Transient
// failures are retried: the user has just completed a sign-in and should
// not be sent back to the form for a network hiccup.
func CompleteWebLogin(sessionToken string) (*TokenResponse, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		t, err := OAuthToken(sessionToken)
		if err == nil {
			return t, nil
		}
		if errors.Is(err, ErrInteractiveChallenge) {
			return nil, err
		}
		var fe *FxaError
		if errors.As(err, &fe) && fe.Status >= 400 && fe.Status < 500 {
			return nil, err // Mozilla rejected the session itself
		}
		lastErr = err
		time.Sleep(time.Duration(attempt+1) * time.Second)
	}
	return nil, lastErr
}

func RefreshToken(refresh string) (*TokenResponse, error) {
	payload := map[string]any{"client_id": firefoxClientID, "grant_type": "refresh_token", "refresh_token": refresh, "scope": oauthScope}
	data, err := fxaDo("POST", "/oauth/token", "", payload)
	var fe *FxaError
	if errors.As(err, &fe) && fe.Status == http.StatusNotAcceptable {
		data, err = fxaDoURLContext(context.Background(), "POST", fxaOAuthTokenURL, "", payload)
	}
	if err != nil {
		return nil, err
	}
	return tokenFrom(data, refresh), nil
}

func DestroyToken(token string) {
	fxaDo("POST", "/oauth/destroy", "", map[string]any{"client_id": firefoxClientID, "token": token})
}

func tokenFrom(data map[string]any, fallbackRefresh string) *TokenResponse {
	t := &TokenResponse{
		AccessToken:  asString(data, "access_token"),
		RefreshToken: asString(data, "refresh_token"),
		Scope:        asString(data, "scope"),
	}
	if t.RefreshToken == "" {
		t.RefreshToken = fallbackRefresh
	}
	if f, ok := data["expires_in"].(float64); ok {
		t.ExpiresIn = int64(f)
	}
	return t
}

type Profile struct {
	Email       string `json:"email"`
	DisplayName string `json:"displayName"`
}

func FetchProfile(accessToken string) (*Profile, error) {
	req, _ := http.NewRequest("GET", fxaProfileURL, nil)
	applyHeaders(req.Header)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := Client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body := readBody(resp, 1<<20)
	if resp.StatusCode != 200 {
		return nil, &HTTPError{Status: resp.StatusCode, Msg: fmt.Sprintf("profile: HTTP %d", resp.StatusCode)}
	}
	var p Profile
	return &p, json.Unmarshal(body, &p)
}

// Firefox's OAuth endpoint expects its native request header profile.
func applyOAuthHeaders(h http.Header) {
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Accept", "application/json;q=0.9,*/*;q=0.2")
	h.Set("Accept-Encoding", "identity")
	h.Set("Accept-Language", "en-US, en")
	h.Set("Cache-Control", "no-cache")
	h.Set("Pragma", "no-cache")
	h.Set("Sec-Fetch-Dest", "empty")
	h.Set("Sec-Fetch-Mode", "no-cors")
	h.Set("Sec-Fetch-Site", "none")
	h.Set("Priority", "u=4")
}
