package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	desktopTestCode = "fixture-only-access"
	desktopPayload  = `{"username":"fixture","password":"fixture-only-digest","deviceId":"fixture-client"}`
	desktopVerify   = "/access_code_verify"
	desktopInit     = "/music/api/v1/initialization/state"
	desktopLogin    = "/music/api/v1/user/password-login"
)

func desktopFixture(t *testing.T, handler http.HandlerFunc) DesktopGateway {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	pin := sha256.Sum256(server.Certificate().RawSubjectPublicKeyInfo)
	return DesktopGateway{Origin: server.URL, SPKI: hex.EncodeToString(pin[:])}
}

func TestDesktopGatewayLogin(t *testing.T) {
	// TLS, verification, initialization and login all stay inside this fixture.
	var calls atomic.Int32
	gate := desktopFixture(t, func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		expected := []string{desktopVerify, desktopInit, desktopLogin}
		if n > 3 || r.RequestURI != expected[n-1] || r.TLS == nil {
			t.Error("unexpected gateway request or retry")
			w.WriteHeader(400)
			return
		}
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected ambient credentials")
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || (n < 3 && (r.Method != "GET" || len(body) != 0)) {
			t.Error("unexpected gate request method or body")
		}
		if r.Header.Get("X-Access-Code") != base64.StdEncoding.EncodeToString([]byte(desktopTestCode)) ||
			r.Header.Get("X-Access-Source") != "app" {
			t.Error("incorrect gate headers")
		}
		if n >= 2 && (r.Header.Get("authx") == "" || r.Header.Get("X-Music-API") != "") {
			t.Error("music adapter did not use signed gateway mode")
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "fixture=ignored")
		switch n {
		case 1:
			io.WriteString(w, `{"ok":true}`)
		case 2:
			io.WriteString(w, `{"code":0,"data":{"initialized":true}}`)
		case 3:
			if r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" || string(body) != desktopPayload {
				t.Error("unexpected music login payload")
			}
			io.WriteString(w, `{"code":0,"data":{"userToken":"fixture-music","user":{"role":"member"}}}`)
		}
	})
	ctx := context.Background()
	for _, code := range []string{"", " ", strings.Repeat("a", 1025)} {
		data, status := gate.Login(ctx, code, []byte(desktopPayload))
		if data != nil || status != "FNOS_ACCESS_REQUIRED" || calls.Load() != 0 {
			t.Fatal("invalid input reached the gateway")
		}
	}
	data, status := gate.Login(ctx, desktopTestCode, []byte(desktopPayload))
	var result struct {
		UserToken string `json:"userToken"`
		User      struct{ Role string }
	}
	if status != "" || calls.Load() != 3 || json.Unmarshal(data, &result) != nil ||
		result.UserToken != "fixture-music" || result.User.Role != "member" {
		t.Fatal("gateway did not return the expected music session")
	}
}

func TestDesktopGatewayFailures(t *testing.T) {
	var redirected atomic.Int32
	other := desktopFixture(t, func(w http.ResponseWriter, r *http.Request) {
		redirected.Add(1)
		w.WriteHeader(404)
	})
	cases := []struct {
		name       string
		step       int32
		status     int
		body, want string
	}{
		{"unauthorized", 1, 401, "ignored", "FNOS_ACCESS_INVALID"},
		{"forbidden", 1, 403, "ignored", "FNOS_ACCESS_INVALID"},
		{"limit", 1, 429, "ignored", "FNOS_ACCESS_LIMIT"},
		{"html", 1, 200, "<html>fixture</html>", gatewayUnavailable},
		{"false", 1, 200, "false", "FNOS_ACCESS_INVALID"},
		{"unknown", 1, 200, "unrecognized", gatewayUnavailable},
		{"oversize", 1, 200, strings.Repeat(" ", 65537), gatewayUnavailable},
		{"invalid-gate", 1, 200, "{\"code\":401}", "FNOS_ACCESS_INVALID"},
		{"blocked-gate", 1, 200, "{\"ok\":false}", "FNOS_ACCESS_INVALID"},
		{"uninitialized", 2, 200, "{\"code\":0,\"data\":{\"initialized\":false}}", musicUnavailable},
		{"verify-redirect", 1, 307, "", gatewayUnavailable},
		{"init-redirect", 2, 302, "", musicUnavailable},
		{"login-redirect", 3, 307, "", musicUnavailable},
		{"init-error", 2, 200, `{"code":123,"msg":"private fixture"}`, musicUnavailable},
		{"invalid-init", 2, 200, `{"code":null}`, musicUnavailable},
		{"bad-response", 3, 200, "invalid", musicUnavailable},
		{"invalid-login", 3, 401, `{"code":120001,"msg":"private fixture"}`, "UPSTREAM_120001"},
		{"login-limit", 3, 429, "ignored", "FNOS_ACCESS_LIMIT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			gate := desktopFixture(t, func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				paths := []string{desktopVerify, desktopInit, desktopLogin}
				if n > tc.step || r.RequestURI != paths[n-1] {
					t.Error("unexpected gateway operation")
					w.WriteHeader(500)
					return
				}
				if n < tc.step {
					w.Header().Set("Content-Type", "application/json")
					io.WriteString(w, `{"code":0,"data":{"initialized":true}}`)
					return
				}
				if tc.status >= 300 && tc.status < 400 {
					w.Header().Set("Location", other.Origin+desktopLogin)
				}
				if tc.name == "html" {
					w.Header().Set("Content-Type", "text/html; charset=utf-8")
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			})
			data, status := gate.Login(context.Background(), desktopTestCode, []byte(desktopPayload))
			if status != tc.want || data != nil || calls.Load() != tc.step || redirected.Load() != 0 {
				t.Fatal("expected sanitized rejection without retry or redirection")
			}
		})
	}
}

func TestDesktopGatewayOriginAndCertificate(t *testing.T) {
	gate := desktopFixture(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("untrusted server received an HTTP request")
	})
	for _, origin := range []string{
		"https://192.0.2.1:443", "https://localhost:443", "http://127.0.0.1:443",
		"https://127.0.0.1", gate.Origin + "/", gate.Origin + "?query=1",
		strings.Replace(gate.Origin, "https://", "https://user@", 1),
	} {
		// Only construct the client. Never dial any non-loopback address.
		invalid := DesktopGateway{Origin: origin, SPKI: gate.SPKI}
		if _, _, closeFn, err := invalid.client(desktopTestCode); err == nil {
			closeFn()
			t.Fatal("accepted an invalid gateway origin")
		}
	}
	for _, invalid := range []string{"00", strings.Repeat("z", 64)} {
		gate.SPKI = invalid
		if gate.Validate() == nil {
			t.Fatal("accepted invalid pin")
		}
	}
	for _, pin := range []string{"", strings.Repeat("0", 64)} {
		gate.SPKI = pin
		if data, status := gate.Login(context.Background(), desktopTestCode, []byte(desktopPayload)); data != nil || status != "FNOS_CERT_CHANGED" {
			t.Fatal("accepted untrusted certificate or wrong public key")
		}
	}
}
