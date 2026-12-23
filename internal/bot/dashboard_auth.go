package bot

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
)

const (
	dashboardStateCookie   = "maintenance_bot_oauth_state"
	dashboardSessionCookie = "maintenance_bot_session"
	dashboardSessionTTL    = 7 * 24 * time.Hour
	oauthResponseLimit     = 1 << 20
)

type dashboardSession struct {
	Login string `json:"login"`
	Exp   int64  `json:"exp"`
}

func (d *dashboard) issueSession(login string) (string, error) {
	payload, err := json.Marshal(dashboardSession{
		Login: login,
		Exp:   d.now().Add(dashboardSessionTTL).Unix(),
	})
	if err != nil {
		return "", fmt.Errorf("marshal session: %w", err)
	}
	encoded := base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, d.sessionSecret)
	_, _ = mac.Write([]byte(encoded))
	signature := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return encoded + "." + signature, nil
}

func (d *dashboard) parseSession(value string) (string, bool) {
	encoded, signature, ok := strings.Cut(value, ".")
	if !ok || encoded == "" || signature == "" {
		return "", false
	}
	got, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil {
		return "", false
	}
	mac := hmac.New(sha256.New, d.sessionSecret)
	_, _ = mac.Write([]byte(encoded))
	if !hmac.Equal(got, mac.Sum(nil)) {
		return "", false
	}
	payload, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return "", false
	}
	var session dashboardSession
	if err := json.Unmarshal(payload, &session); err != nil {
		return "", false
	}
	if session.Login == "" || session.Exp <= d.now().Unix() {
		return "", false
	}
	return session.Login, true
}

func (d *dashboard) currentLogin(r *http.Request) (string, bool) {
	cookie, err := r.Cookie(dashboardSessionCookie)
	if err != nil {
		return "", false
	}
	return d.parseSession(cookie.Value)
}

func (d *dashboard) requireLogin(w http.ResponseWriter, r *http.Request) (string, bool) {
	login, ok := d.currentLogin(r)
	if !ok {
		http.Redirect(w, r, "/dashboard/login", http.StatusFound)
		return "", false
	}
	return login, true
}

func requestIsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	proto := r.Header.Get("X-Forwarded-Proto")
	if i := strings.IndexByte(proto, ','); i >= 0 {
		proto = proto[:i]
	}
	return strings.EqualFold(strings.TrimSpace(proto), "https")
}

func (d *dashboard) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var stateBytes [32]byte
	if _, err := rand.Read(stateBytes[:]); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	state := hex.EncodeToString(stateBytes[:])
	http.SetCookie(w, &http.Cookie{
		Name:     dashboardStateCookie,
		Value:    state,
		Path:     "/",
		MaxAge:   600,
		HttpOnly: true,
		Secure:   requestIsHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
	authorize, err := url.Parse(d.authorizeURL)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	query := authorize.Query()
	query.Set("client_id", d.cfg.DashboardClientID)
	query.Set("redirect_uri", d.cfg.DashboardRedirectURL)
	query.Set("state", state)
	authorize.RawQuery = query.Encode()
	http.Redirect(w, r, authorize.String(), http.StatusFound)
}

func (d *dashboard) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	query := r.URL.Query()
	stateCookie, err := r.Cookie(dashboardStateCookie)
	if err != nil || stateCookie.Value == "" || query.Get("state") == "" {
		http.Error(w, "invalid oauth state", http.StatusBadRequest)
		return
	}
	if !hmac.Equal([]byte(stateCookie.Value), []byte(query.Get("state"))) {
		http.Error(w, "invalid oauth state", http.StatusBadRequest)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     dashboardStateCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   requestIsHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
	if oauthErr := query.Get("error"); oauthErr != "" {
		description := query.Get("error_description")
		if description == "" {
			description = oauthErr
		}
		http.Error(w, "github authorization failed: "+description, http.StatusBadRequest)
		return
	}
	code := query.Get("code")
	if code == "" {
		http.Error(w, "missing oauth code", http.StatusBadRequest)
		return
	}
	accessToken, err := d.exchangeOAuthCode(r.Context(), code)
	if err != nil {
		log.Warn().Err(err).Msg("dashboard oauth code exchange failed")
		http.Error(w, "github authorization failed", http.StatusBadGateway)
		return
	}
	login, err := d.fetchGitHubLogin(r.Context(), accessToken)
	if err != nil {
		log.Warn().Err(err).Msg("dashboard fetch github user failed")
		http.Error(w, "github authorization failed", http.StatusBadGateway)
		return
	}
	session, err := d.issueSession(login)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     dashboardSessionCookie,
		Value:    session,
		Path:     "/",
		MaxAge:   int(dashboardSessionTTL.Seconds()),
		HttpOnly: true,
		Secure:   requestIsHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, "/dashboard", http.StatusFound)
}

func (d *dashboard) exchangeOAuthCode(ctx context.Context, code string) (string, error) {
	form := url.Values{}
	form.Set("client_id", d.cfg.DashboardClientID)
	form.Set("client_secret", d.cfg.DashboardClientSecret)
	form.Set("code", code)
	form.Set("redirect_uri", d.cfg.DashboardRedirectURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("build oauth token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "maintenance-bot")
	resp, err := d.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("request oauth token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, oauthResponseLimit))
	if err != nil {
		return "", fmt.Errorf("read oauth token response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("oauth token endpoint returned %d", resp.StatusCode)
	}
	var payload struct {
		AccessToken      string `json:"access_token"`
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", fmt.Errorf("decode oauth token response: %w", err)
	}
	if payload.Error != "" {
		return "", fmt.Errorf("oauth token error: %s (%s)", payload.Error, payload.ErrorDescription)
	}
	if payload.AccessToken == "" {
		return "", errors.New("oauth token response has no access_token")
	}
	return payload.AccessToken, nil
}

func (d *dashboard) fetchGitHubLogin(ctx context.Context, accessToken string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.userURL, nil)
	if err != nil {
		return "", fmt.Errorf("build github user request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "maintenance-bot")
	resp, err := d.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("request github user: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, oauthResponseLimit))
	if err != nil {
		return "", fmt.Errorf("read github user response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("github user endpoint returned %d", resp.StatusCode)
	}
	var payload struct {
		Login string `json:"login"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", fmt.Errorf("decode github user response: %w", err)
	}
	if payload.Login == "" {
		return "", errors.New("github user response has no login")
	}
	return payload.Login, nil
}

func (d *dashboard) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     dashboardSessionCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   requestIsHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, "/", http.StatusFound)
}
