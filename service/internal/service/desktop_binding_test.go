package service

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAccessCodeBindingThroughAdminAndRestart(t *testing.T) {
	const username = "local-fixture"
	const password = "example-music-password"
	const code = "user-supplied-test-code"
	const token = "mock-fnmusic-session"
	var checks, init, login, me atomic.Int32
	var expired atomic.Bool
	gate := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/access_code_verify" {
			checks.Add(1)
		}
		if r.Header.Get("X-Access-Code") != base64.StdEncoding.EncodeToString([]byte(code)) || r.Header.Get("X-Access-Source") != "app" {
			http.Error(w, "denied", 401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/access_code_verify":
			w.WriteHeader(http.StatusNoContent)
		case "/music/api/v1/initialization/state":
			init.Add(1)
			io.WriteString(w, `{"code":0,"data":{}}`)
		case "/music/api/v1/user/password-login":
			login.Add(1)
			var in map[string]string
			pass := sha256.Sum256([]byte(password))
			if json.NewDecoder(r.Body).Decode(&in) != nil || len(in) != 3 || in["password"] != hex.EncodeToString(pass[:]) || in["username"] != username || in["deviceId"] == "" || r.Method != "POST" {
				t.Error("unexpected binding payload")
			}
			json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"userToken": token, "user": map[string]string{"role": "member"}}})
		default:
			t.Error("unexpected request")
			w.WriteHeader(500)
		}
	}))
	defer gate.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/yinqiao/v1/auth/me" || r.Header.Get("X-Access-Code") != "" || r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("unexpected API request")
			w.WriteHeader(500)
			return
		}
		me.Add(1)
		if expired.Load() {
			w.WriteHeader(401)
			io.WriteString(w, `{"ok":false,"error":{"code":"EXPIRED"}}`)
			return
		}
		io.WriteString(w, `{"ok":true,"data":{"role":"member"}}`)
	}))
	defer api.Close()
	dir := t.TempDir()
	cfg := Config{ManagementOrigin: "https://desktop.example.test", EnableSubsonic: true, ListenAddr: "127.0.0.1:0"}
	cfg.GatewayOrigin = gate.URL
	pin := sha256.Sum256(gate.Certificate().RawSubjectPublicKeyInfo)
	cfg.GatewayPin = hex.EncodeToString(pin[:])
	cfg.APIBaseURL = api.URL + "/yinqiao/v1"
	cfg.CredentialFile = filepath.Join(dir, "vault")
	cfg.CredentialKey = filepath.Join(dir, "key")
	cfg.SettingsFile = filepath.Join(dir, "settings")
	var logs bytes.Buffer
	makeServer := func() *Server {
		s, err := NewServer(cfg, log.New(&logs, "", 0))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := makeServer()

	bind := func(fields map[string]string, want int) {
		t.Helper()
		b, _ := json.Marshal(fields)
		r := httptest.NewRequest("POST", "/yinqiao/accounts", bytes.NewReader(b))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", cfg.ManagementOrigin)
		r.RemoteAddr = "127.0.0.1:12345"
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != want || strings.Contains(w.Body.String(), token) || strings.Contains(w.Body.String(), password) || strings.Contains(w.Body.String(), code) {
			t.Fatalf("binding status %d, expected %d or sensitive field", w.Code, want)
		}
	}
	ping := func(s http.Handler, expected int) {
		t.Helper()
		const salt = "fixture"
		h := md5.Sum([]byte(password + salt))
		values := url.Values{"u": {username}, "s": {salt}, "t": {hex.EncodeToString(h[:])}, "f": {"json"}}
		r := httptest.NewRequest("POST", "/rest/ping.view", strings.NewReader(values.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		var out struct {
			Root struct {
				Status string
				Error  struct{ Code int }
			} `json:"subsonic-response"`
		}
		if json.Unmarshal(w.Body.Bytes(), &out) != nil || out.Root.Error.Code != expected || (expected == 0) != (out.Root.Status == "ok") {
			t.Errorf("incorrect player response for %d", expected)
		}
	}
	bind(map[string]string{}, 400)
	fields := map[string]string{"username": username, "password": password}
	if checks.Load() != 0 {
		t.Fatal("empty request triggered verification")
	}
	fields["accessCode"] = "rejected.test"
	bind(fields, 401)
	if init.Load() != 0 || login.Load() != 0 {
		t.Fatal("music was contacted on access failure")
	}
	ping(s, 41)
	fields["accessCode"] = code
	bind(fields, 200)
	delete(fields, "accessCode")
	bind(fields, 400)
	ping(s, 0)
	fresh := makeServer()
	ping(fresh, 0)
	if _, err := fresh.auth.loginAndRemember(context.Background(), username, "wrong"); err == nil {
		t.Fatal("invalid password reused a bound session")
	}
	if session, err := fresh.auth.loginAndRemember(context.Background(), username, password); err != nil || !session.bound || session.Token != token {
		t.Fatal("password-based protocol lost the bound session")
	}
	data, err := os.ReadFile(cfg.CredentialFile)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := decrypt(fresh.auth.vault.key, data)
	if err != nil || bytes.Contains(plain, []byte(code)) || bytes.Contains(plain, []byte(base64.StdEncoding.EncodeToString([]byte(code)))) {
		t.Fatal("access code persisted inside encrypted vault")
	}
	for _, secret := range []string{code, password, token, base64.StdEncoding.EncodeToString([]byte(code))} {
		if bytes.Contains(data, []byte(secret)) || strings.Contains(logs.String(), secret) {
			t.Fatal("secret exposed")
		}
	}
	expired.Store(true)
	ping(fresh, 41)
	if checks.Load() != 2 || init.Load() != 1 || login.Load() != 1 || me.Load() != 3 {
		t.Fatal("unexpected call count or automatic credential retry")
	}
}

func TestDesktopTrustBoundary(t *testing.T) {
	const origin = "https://desktop.example.test"
	for _, invalid := range []string{"http://desktop.example.test", origin + "/", origin + "?x", origin + "#a", "https://*.example.test", "https://user@desktop.example.test"} {
		if (Config{ManagementOrigin: invalid}).validateDesktop() == nil {
			t.Errorf("accepted invalid management origin %q", invalid)
		}
	}
	gate := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("blocked request reached the gateway")
	}))
	defer gate.Close()
	dir := t.TempDir()
	cfg := Config{GatewayOrigin: gate.URL, ManagementOrigin: origin, APIBaseURL: gate.URL,
		CredentialFile: filepath.Join(dir, "vault"), CredentialKey: filepath.Join(dir, "key")}
	s, err := NewServer(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	newRequest := func() *http.Request {
		r := httptest.NewRequest("POST", "/yinqiao/accounts", strings.NewReader(`{"username":"fixture","password":"pass","accessCode":"code"}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", origin)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.Header.Set("X-Forwarded-Host", "desktop.example.test")
		r.Header.Set("X-Forwarded-Proto", "https")
		r.RemoteAddr = "127.0.0.1:12345"
		return r
	}
	for name, mutate := range map[string]func(*http.Request){
		"absent":     func(r *http.Request) { r.Header.Del("Origin") },
		"null":       func(r *http.Request) { r.Header.Set("Origin", "null") },
		"http":       func(r *http.Request) { r.Header.Set("Origin", "http://desktop.example.test") },
		"host":       func(r *http.Request) { r.Header.Set("Origin", "https://"+r.Host) },
		"port":       func(r *http.Request) { r.Header.Set("Origin", origin+":8443") },
		"duplicate":  func(r *http.Request) { r.Header.Add("Origin", origin) },
		"cross-site": func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") },
		"remote":     func(r *http.Request) { r.RemoteAddr = "192.0.2.10:12345" },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRequest()
			mutate(r)
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != http.StatusForbidden {
				t.Errorf("got %d, want 403", w.Code)
			}
		})
	}
	r := newRequest()
	r.Method = "GET"
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), origin) || strings.Contains(w.Body.String(), gate.URL) {
		t.Error("management page should receive its exact trusted origin, not the login target")
	}
	s.config.ManagementOrigin = ""
	r = newRequest()
	r.Host = "desktop.example.test"
	w = httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal("plaintext or forwarded header trusted")
	}
	r = httptest.NewRequest("POST", origin+"/yinqiao/accounts", nil)
	r.Header.Set("Origin", origin)
	if !s.trustedDesktop(r) {
		t.Fatal("rejected direct same-origin TLS")
	}
	s.config.GatewayOrigin = ""
	w = httptest.NewRecorder()
	r = newRequest()
	r.Header.Del("Origin")
	s.ServeHTTP(w, r)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "FNOS_ACCESS_DISABLED") {
		t.Fatal("code silently fell back to password-only login")
	}
}

func TestAccessCodeOptional(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var payload map[string]string
		if r.URL.Path != "/auth/login/password" || r.Header.Get("X-Access-Code") != "" || json.NewDecoder(r.Body).Decode(&payload) != nil || len(payload) != 3 || payload["accessCode"] != "" {
			t.Error("unexpected password-only request")
		}
		io.WriteString(w, `{"ok":true,"data":{"userToken":"legacy"}}`)
	}))
	defer api.Close()
	gate := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("empty access code reached gateway")
	}))
	defer gate.Close()
	for i, body := range []string{`{"username":"fixture","password":"pass"}`, `{"username":"fixture","password":"pass","accessCode":"  "}`} {
		dir := t.TempDir()
		cfg := Config{APIBaseURL: api.URL, CredentialFile: filepath.Join(dir, "vault"), CredentialKey: filepath.Join(dir, "key")}
		if i == 1 {
			cfg.GatewayOrigin = gate.URL
		}
		s, err := NewServer(cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/yinqiao/accounts", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != 200 || s.auth.vault.hasBindings() {
			t.Fatalf("legacy binding %d failed", i)
		}
	}
	if calls.Load() != 2 {
		t.Fatal("empty access code did not use the original password login")
	}
}

func TestAccessBoundAPIIsLocal(t *testing.T) {
	for _, remote := range []string{"https://music.example.test", "http://localhost", "http://user@127.0.0.1"} {
		if (&apiClient{baseURL: remote}).restrictToLocalAPI() == nil {
			t.Fatal("accepted remote API")
		}
	}
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("API client followed a redirect")
	}))
	defer other.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer api.Close()
	c := &apiClient{baseURL: api.URL, client: &http.Client{}, streamClient: streamHTTPClient(0)}
	if err := c.restrictToLocalAPI(); err != nil {
		t.Fatal(err)
	}
	for _, client := range []*http.Client{c.client, c.streamClient} {
		if client.Transport.(*http.Transport).Proxy != nil {
			t.Fatal("API client uses proxy")
		}
		resp, err := client.Get(api.URL)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusTemporaryRedirect {
			t.Fatal("redirect not stopped")
		}
	}
}
