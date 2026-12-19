package owlet

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeOwlet stands in for Firebase, Ayla and Owlet's camera key service.
type fakeOwlet struct {
	refreshes, signIns, activations atomic.Int32
	aylaRefuseOnce                  atomic.Bool
}

func (f *fakeOwlet) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	android := func(r *http.Request) bool {
		return r.Header.Get("X-Android-Package") == androidPackage && r.Header.Get("X-Android-Cert") == androidCert
	}
	mux.HandleFunc("POST /firebase/verify", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		if !android(r) || r.URL.Query().Get("key") != "fbkey" {
			http.Error(w, `{"error":{"message":"API key not valid"}}`, http.StatusForbidden)
			return
		}
		if in["password"] != "secret" {
			http.Error(w, `{"error":{"message":"INVALID_LOGIN_CREDENTIALS"}}`, http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"idToken":"id1","refreshToken":"rt1"}`))
	})
	mux.HandleFunc("POST /firebase/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if !android(r) || r.PostForm.Get("refresh_token") != "rt1" {
			http.Error(w, `{"error":{"message":"INVALID_REFRESH_TOKEN"}}`, http.StatusBadRequest)
			return
		}
		f.refreshes.Add(1)
		_, _ = w.Write([]byte(`{"id_token":"id2","refresh_token":"rt2","expires_in":"3600"}`))
	})
	mux.HandleFunc("GET /mini/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "id2" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"mini_token":"mini"}`))
	})
	mux.HandleFunc("POST /signin", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in["token"] != "mini" || in["app_id"] != "app" || in["provider"] != "owl_id" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		f.signIns.Add(1)
		_, _ = w.Write([]byte(`{"access_token":"ayla","expires_in":86400}`))
	})
	ayla := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if f.aylaRefuseOnce.CompareAndSwap(true, false) || r.Header.Get("Authorization") != "auth_token ayla" {
				http.Error(w, "expired", http.StatusUnauthorized)
				return
			}
			next(w, r)
		}
	}
	mux.HandleFunc("GET /api/devices.json", ayla(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"device":{"dsn":"AC000W000000001","product_name":"Smart Sock","model":"AY001MTL1"}},
			{"device":{"dsn":"OCD000000000042","product_name":"Nursery","model":"Owlet Cam","lan_ip":"192.168.1.40"}}]`))
	}))
	mux.HandleFunc("POST /api/dsns/AC000W000000001/properties/APP_ACTIVE/datapoints.json", ayla(func(w http.ResponseWriter, r *http.Request) {
		f.activations.Add(1)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{}`))
	}))
	mux.HandleFunc("GET /api/dsns/AC000W000000001/properties.json", ayla(func(w http.ResponseWriter, r *http.Request) {
		vitals, _ := json.Marshal(`{"ox":97,"hr":128,"bat":81,"chg":0,"st":36,"mv":3,"bso":true}`)
		_, _ = w.Write([]byte(`[{"property":{"name":"REAL_TIME_VITALS","value":` + string(vitals) + `,"data_updated_at":"2026-12-19T20:00:00Z"}},
			{"property":{"name":"LOW_OX_ALRT","value":1}},{"property":{"name":"HIGH_HR_ALRT","value":0}},{"property":{"name":"SOCK_OFF","value":0}}]`))
	}))
	mux.HandleFunc("GET /kms/{dsn}", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "id2" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		if r.PathValue("dsn") != "OCD000000000042" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{"tutkid":"UIDUIDUIDUIDUIDUID11","authKey":"ak","password":"pw"}`))
	})
	return mux
}

func testRegion(url string) Region {
	return Region{
		Name: "test", FirebaseKey: "fbkey", MiniURL: url + "/mini/", SignInURL: url + "/signin", APIURL: url + "/api",
		AylaAppID: "app", AylaAppSecret: "s", CameraKeysURL: url + "/kms/%s", AndroidPackage: androidPackage, AndroidCert: androidCert,
	}
}

func setup(t *testing.T) (*fakeOwlet, Region, *http.Client) {
	t.Helper()
	f := &fakeOwlet{}
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	oldFB, oldST := firebaseURL, secureTokenURL
	firebaseURL, secureTokenURL = srv.URL+"/firebase/verify", srv.URL+"/firebase/token"
	t.Cleanup(func() { firebaseURL, secureTokenURL = oldFB, oldST })
	return f, testRegion(srv.URL), srv.Client()
}

func TestLogin(t *testing.T) {
	_, region, client := setup(t)
	token, err := Login(context.Background(), client, region, "me@example.com", "secret")
	if err != nil || token != "rt1" {
		t.Fatalf("%q %v", token, err)
	}
	_, err = Login(context.Background(), client, region, "me@example.com", "wrong")
	if err == nil || !strings.Contains(err.Error(), "wrong email or password") || strings.Contains(err.Error(), "wrong\"") {
		t.Fatalf("bad password: %v", err)
	}
}

func TestProviderCamerasVitalsAndKeys(t *testing.T) {
	f, region, client := setup(t)
	auth := NewAuth(region, "rt1", client)
	var saved string
	auth.OnRefreshToken = func(s string) { saved = s }
	p := &Provider{Client: &Client{Auth: auth, HTTP: client}, Configured: []CameraConfig{{DSN: "0cd000000000099", Host: "10.0.0.9"}}}
	ctx := context.Background()

	cams, err := p.Cameras(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(cams) != 2 || cams[0].ID != "OCD000000000099" || cams[1].ID != "OCD000000000042" || cams[1].Name != "Nursery" {
		t.Fatalf("cameras %+v", cams)
	}
	if saved != "rt2" {
		t.Fatalf("new refresh token not handed out: %q", saved)
	}
	if p.host("OCD000000000042") != "192.168.1.40" || p.host("OCD000000000099") != "10.0.0.9" {
		t.Fatal("camera hosts")
	}

	// An expired Ayla token: signed in again once, transparently.
	f.aylaRefuseOnce.Store(true)
	readings, err := p.Vitals(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(readings) != 1 {
		t.Fatalf("vitals %+v", readings)
	}
	v := readings[0]
	if v.DeviceID != "AC000W000000001" || v.HeartRate != 128 || v.Oxygen != 97 || v.Battery != 81 || v.Charging || !v.Monitoring ||
		v.Movement != 3 || v.SkinTemp != 36 || len(v.Alerts) != 1 || v.Alerts[0] != "low_oxygen" || v.Time.IsZero() {
		t.Fatalf("vitals %+v", v)
	}
	if f.activations.Load() != 1 || f.signIns.Load() != 2 || f.refreshes.Load() != 1 {
		t.Fatalf("activations %d sign-ins %d refreshes %d", f.activations.Load(), f.signIns.Load(), f.refreshes.Load())
	}

	keys, err := p.Client.CameraKeys(ctx, "OCD000000000042")
	if err != nil || keys.UID != "UIDUIDUIDUIDUIDUID11" || keys.AuthKey != "ak" || keys.Password != "pw" {
		t.Fatalf("%+v %v", keys, err)
	}
	if _, err := p.Client.CameraKeys(ctx, "OCD000000000099"); err == nil || !strings.Contains(err.Error(), "not a camera of this Owlet account") {
		t.Fatalf("foreign camera: %v", err)
	}
}

func TestExpiredRefreshToken(t *testing.T) {
	_, region, client := setup(t)
	auth := NewAuth(region, "stale", client)
	_, err := auth.IDToken(context.Background())
	if err == nil || !strings.Contains(err.Error(), "babycam login") {
		t.Fatalf("%v", err)
	}
}

func TestParseVitalsSock2(t *testing.T) {
	props := map[string]Property{
		"CHARGE_STATUS": {Value: json.RawMessage(`0`)},
		"OXYGEN_LEVEL":  {Value: json.RawMessage(`99`)},
		"HEART_RATE":    {Value: json.RawMessage(`"140"`), DataUpdatedAt: "2026-12-19T20:00:00Z"},
		"BATT_LEVEL":    {Value: json.RawMessage(`55`)},
		"SOCK_OFF":      {Value: json.RawMessage(`1`)},
	}
	v, ok := ParseVitals(props)
	if !ok || v.Oxygen != 99 || v.HeartRate != 140 || v.Battery != 55 || v.Monitoring || v.Time.IsZero() {
		t.Fatalf("%+v %t", v, ok)
	}
	if _, ok := ParseVitals(map[string]Property{"FOO": {}}); ok {
		t.Fatal("a device without vitals")
	}
}

func TestTokenFile(t *testing.T) {
	f := TokenFile{Path: filepath.Join(t.TempDir(), "owlet-token.json")}
	if tok, err := f.Load("env1"); err != nil || tok != "env1" {
		t.Fatalf("%q %v", tok, err)
	}
	if err := f.Save("env1", "newer"); err != nil {
		t.Fatal(err)
	}
	if tok, _ := f.Load("env1"); tok != "newer" {
		t.Fatalf("saved token not used: %q", tok)
	}
	if tok, _ := f.Load("env2"); tok != "env2" {
		t.Fatalf("a new env token must win: %q", tok)
	}
}

func TestNormalizeDSN(t *testing.T) {
	if NormalizeDSN(" 0cd123 ") != "OCD123" || NormalizeDSN("ocd9") != "OCD9" {
		t.Fatal(NormalizeDSN("0cd123"))
	}
}

func TestIsCameraIgnoresTheGivenName(t *testing.T) {
	for _, tc := range []struct {
		d    Device
		want bool
	}{
		{Device{DSN: "OCD123", ProductName: "Nursery"}, true},
		{Device{DSN: "AC000W1", Model: "Owlet Cam 2"}, true},
		{Device{DSN: "AC000W2", ProductName: "Cameron's sock", Model: "SS3"}, false},
	} {
		if got := isCamera(tc.d); got != tc.want {
			t.Errorf("isCamera(%+v) = %t", tc.d, got)
		}
	}
}
