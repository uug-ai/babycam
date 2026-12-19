// Package owlet is the Owlet provider: Owlet Cam and Dream Duo cameras and
// Smart Sock / Dream Sock vitals.
//
// Owlet has no public API. The provider signs in like the Owlet app, as
// the community projects pyowletapi (Home Assistant's Owlet integration)
// and Owlet-To-Rtsp do: a Firebase account (email and password once, then
// a refresh token), Ayla Networks' cloud for the sock's vitals, and
// Owlet's camera key service for each camera's ThroughTek Kalay (TUTK)
// credentials. The camera's video comes straight from the camera over the
// LAN (TUTK P2P with DTLS, see internal/tutk), so the agent must run on the
// camera's network. Owlet can change or block any of this at any time.
package owlet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Region is an Owlet account region: its Firebase project and Ayla cloud.
type Region struct {
	Name           string
	FirebaseKey    string
	MiniURL        string // Ayla SSO: Firebase ID token -> mini token
	SignInURL      string // Ayla: mini token -> access token
	APIURL         string // Ayla device API
	AylaAppID      string
	AylaAppSecret  string
	CameraKeysURL  string // Owlet's camera key service, %s = camera DSN
	AndroidPackage string
	AndroidCert    string
}

// The Owlet app's identity: Owlet's Firebase keys only accept requests that
// carry it. Values as published by pyowletapi.
const (
	androidPackage = "com.owletcare.owletcare"
	androidCert    = "2A3BC26DB0B8B0792DBE28E6FFDC2598F9B12B74"
	cameraKeysURL  = "https://camera-kms.owletdata.com/kms/%s"
)

// Regions are the Owlet account regions (OWLET_REGION).
var Regions = map[string]Region{
	"world": {
		Name:          "world",
		FirebaseKey:   "AIzaSyCsDZ8kWxQuLJAMVnmEhEkayH1TSxKXfGA",
		MiniURL:       "https://ayla-sso.owletdata.com/mini/",
		SignInURL:     "https://user-field-1a2039d9.aylanetworks.com/api/v1/token_sign_in",
		APIURL:        "https://ads-field-1a2039d9.aylanetworks.com/apiv1",
		AylaAppID:     "sso-prod-3g-id",
		AylaAppSecret: "sso-prod-UEjtnPCtFfjdwIwxqnC0OipxRFU",
		CameraKeysURL: cameraKeysURL, AndroidPackage: androidPackage, AndroidCert: androidCert,
	},
	"europe": {
		Name:          "europe",
		FirebaseKey:   "AIzaSyDm6EhV70wudwN3iOSq3vTjtsdGjdFLuuM",
		MiniURL:       "https://ayla-sso.eu.owletdata.com/mini/",
		SignInURL:     "https://user-field-eu-1a2039d9.aylanetworks.com/api/v1/token_sign_in",
		APIURL:        "https://ads-field-eu-1a2039d9.aylanetworks.com/apiv1",
		AylaAppID:     "OwletCare-Android-EU-fw-id",
		AylaAppSecret: "OwletCare-Android-EU-JKupMPBoj_Npce_9a95Pc8Qo0Mw",
		CameraKeysURL: cameraKeysURL, AndroidPackage: androidPackage, AndroidCert: androidCert,
	},
}

// firebaseURL and secureTokenURL are Google's Firebase Auth endpoints.
var (
	firebaseURL    = "https://www.googleapis.com/identitytoolkit/v3/relyingparty/verifyPassword"
	secureTokenURL = "https://securetoken.googleapis.com/v1/token"
)

// AuthError is a refused sign-in.
type AuthError struct {
	Step   string
	Status int
	Body   string
}

// RequestError is a request to Owlet that got no answer (network, timeout).
type RequestError struct {
	Step string
	Err  error
}

func (e *RequestError) Error() string { return fmt.Sprintf("owlet %s: %v", e.Step, e.Err) }
func (e *RequestError) Unwrap() error { return e.Err }

// requestTimeout bounds every Owlet request, its answer included.
const requestTimeout = 30 * time.Second

// isStep tells whether err comes from the given step, answered or not.
func isStep(err error, step string) bool {
	var ae *AuthError
	if errors.As(err, &ae) {
		return ae.Step == step
	}
	var re *RequestError
	return errors.As(err, &re) && re.Step == step
}

func (e *AuthError) Error() string {
	msg := fmt.Sprintf("owlet %s: HTTP %d", e.Step, e.Status)
	if e.Body != "" {
		msg += ": " + e.Body
	}
	return msg
}

// Login signs in with the account's email and password once and returns
// the Firebase refresh token the agent keeps using (OWLET_REFRESH_TOKEN).
func Login(ctx context.Context, client *http.Client, region Region, email, password string) (string, error) {
	body, _ := json.Marshal(map[string]any{"email": email, "password": password, "returnSecureToken": true})
	var out struct {
		IDToken      string `json:"idToken"`
		RefreshToken string `json:"refreshToken"`
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, firebaseURL+"?key="+url.QueryEscape(region.FirebaseKey), bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	androidHeaders(req, region)
	if err := do(client, req, "sign-in", &out); err != nil {
		var ae *AuthError
		if errors.As(err, &ae) && strings.Contains(ae.Body, "INVALID_LOGIN_CREDENTIALS") {
			return "", fmt.Errorf("wrong email or password (or the account is in the other region, see OWLET_REGION): %w", err)
		}
		return "", err
	}
	if out.RefreshToken == "" {
		return "", errors.New("owlet sign-in: no refresh token in the answer")
	}
	return out.RefreshToken, nil
}

// Auth keeps the account's tokens: a Firebase ID token (Owlet's camera key
// service) and an Ayla access token (the device API), both refreshed from
// the Firebase refresh token.
type Auth struct {
	Region Region
	HTTP   *http.Client
	// OnRefreshToken is called when Firebase hands out a new refresh token.
	OnRefreshToken func(string)

	mu         sync.Mutex
	refresh    string
	idToken    string
	idExpires  time.Time
	ayla       string
	aylaExpiry time.Time
	now        func() time.Time
}

// NewAuth starts from a refresh token.
func NewAuth(region Region, refreshToken string, client *http.Client) *Auth {
	return &Auth{Region: region, HTTP: client, refresh: refreshToken, now: time.Now}
}

// IDToken returns a valid Firebase ID token.
func (a *Auth) IDToken(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.idTokenLocked(ctx)
}

func (a *Auth) idTokenLocked(ctx context.Context) (string, error) {
	if a.idToken != "" && a.now().Before(a.idExpires) {
		return a.idToken, nil
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {a.refresh}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, secureTokenURL+"?key="+url.QueryEscape(a.Region.FirebaseKey), strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	androidHeaders(req, a.Region)
	var out struct {
		IDToken      string `json:"id_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    string `json:"expires_in"`
	}
	if err := do(a.HTTP, req, "token refresh", &out); err != nil {
		var ae *AuthError
		if errors.As(err, &ae) && ae.Status == http.StatusBadRequest {
			return "", fmt.Errorf("the Owlet refresh token is no longer valid, run babycam login again: %w", err)
		}
		return "", err
	}
	if out.IDToken == "" {
		return "", errors.New("owlet token refresh: no ID token in the answer")
	}
	seconds, _ := strconv.Atoi(out.ExpiresIn)
	if seconds <= 0 {
		seconds = 3600
	}
	a.idToken, a.idExpires = out.IDToken, a.now().Add(time.Duration(seconds)*time.Second-2*time.Minute)
	if out.RefreshToken != "" && out.RefreshToken != a.refresh {
		a.refresh = out.RefreshToken
		if a.OnRefreshToken != nil {
			a.OnRefreshToken(out.RefreshToken)
		}
	}
	return a.idToken, nil
}

// AylaToken returns a valid Ayla access token.
func (a *Auth) AylaToken(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ayla != "" && a.now().Before(a.aylaExpiry) {
		return a.ayla, nil
	}
	id, err := a.idTokenLocked(ctx)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.Region.MiniURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", id)
	var mini struct {
		MiniToken string `json:"mini_token"`
	}
	if err := do(a.HTTP, req, "Ayla SSO", &mini); err != nil {
		return "", err
	}
	body, _ := json.Marshal(map[string]string{
		"app_id": a.Region.AylaAppID, "app_secret": a.Region.AylaAppSecret,
		"provider": "owl_id", "token": mini.MiniToken,
	})
	req, err = http.NewRequestWithContext(ctx, http.MethodPost, a.Region.SignInURL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := do(a.HTTP, req, "Ayla sign-in", &out); err != nil {
		return "", err
	}
	if out.AccessToken == "" {
		return "", errors.New("owlet Ayla sign-in: no access token in the answer")
	}
	if out.ExpiresIn <= 0 {
		out.ExpiresIn = 3600
	}
	a.ayla, a.aylaExpiry = out.AccessToken, a.now().Add(time.Duration(out.ExpiresIn)*time.Second-time.Minute)
	return a.ayla, nil
}

// ForgetAyla drops the Ayla token after the API refused it.
func (a *Auth) ForgetAyla() {
	a.mu.Lock()
	a.ayla = ""
	a.mu.Unlock()
}

func androidHeaders(req *http.Request, r Region) {
	req.Header.Set("X-Android-Package", r.AndroidPackage)
	req.Header.Set("X-Android-Cert", r.AndroidCert)
}

// do sends req and decodes a JSON answer into out; anything but 2xx is an
// AuthError with the start of the body (never the request's secrets).
func do(client *http.Client, req *http.Request, step string, out any) error {
	ctx, cancel := context.WithTimeout(req.Context(), requestTimeout)
	defer cancel()
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		return &RequestError{Step: step, Err: err}
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return &RequestError{Step: step, Err: err}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		snippet := strings.Join(strings.Fields(string(b)), " ")
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
		return &AuthError{Step: step, Status: resp.StatusCode, Body: snippet}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("owlet %s: unexpected answer: %w", step, err)
	}
	return nil
}
