package api

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DesktopGateway is supplied by the operator, never by a request.
// SPKI is an optional hex SHA-256 pin for a self-signed loopback certificate.
type DesktopGateway struct {
	Origin string
	SPKI   string
}

var errCertificate = errors.New("local gateway public key changed")
var errGateway = errors.New("expected a fixed loopback HTTPS origin and optional SHA-256 SPKI pin")

const gatewayUnavailable = "FNOS_GATEWAY_UNAVAILABLE"
const musicUnavailable = "FNOS_MUSIC_UNAVAILABLE"

type localGateTransport struct {
	transport      *http.Transport
	origin, access string
}

func (t *localGateTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.User != nil || r.URL.Scheme+"://"+r.URL.Host != t.origin || r.URL.RawQuery != "" {
		return nil, errors.New("different gateway")
	}
	switch r.URL.Path {
	case "/access_code_verify", "/music/api/v1/initialization/state", "/music/api/v1/user/password-login":
	default:
		return nil, errors.New("unexpected gateway route")
	}
	req := r.Clone(r.Context())
	req.Header.Set("X-Access-Code", t.access)
	req.Header.Set("X-Access-Source", "app")
	return t.transport.RoundTrip(req)
}

// Validate rejects hostnames, implicit ports, userinfo, paths and query strings.
// The caller cannot choose a host using DNS or a discovery/proxy setting.
func (g DesktopGateway) Validate() error {
	target, err := url.Parse(g.Origin)
	if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "::1") ||
		g.Origin != "https://"+target.Host || target.User != nil {
		return errGateway
	}
	if port, err := strconv.ParseUint(target.Port(), 10, 16); err != nil || port == 0 {
		return errGateway
	}
	if g.SPKI != "" {
		pin, err := hex.DecodeString(g.SPKI)
		if err != nil || len(pin) != sha256.Size {
			return errGateway
		}
	}
	return nil
}

func (g DesktopGateway) client(code string) (*http.Client, *url.URL, func(), error) {
	if err := g.Validate(); err != nil {
		return nil, nil, nil, err
	}
	target, _ := url.Parse(g.Origin)
	config := &tls.Config{MinVersion: tls.VersionTLS12}
	if g.SPKI != "" {
		// A self-signed NAS certificate need not name the loopback address.
		// Replace PKI verification only with an independently configured pin.
		config.InsecureSkipVerify = true
		config.VerifyConnection = func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errCertificate
			}
			cert := cs.PeerCertificates[0]
			pin := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
			now := time.Now()
			if !strings.EqualFold(hex.EncodeToString(pin[:]), g.SPKI) || now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
				return errCertificate
			}
			return nil
		}
	}
	tr := &http.Transport{TLSClientConfig: config, MaxResponseHeaderBytes: 64 << 10, DisableKeepAlives: true}
	transport := &localGateTransport{tr, g.Origin, base64.StdEncoding.EncodeToString([]byte(code))}
	client := &http.Client{
		Transport: transport, Timeout: 6 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return client, target, tr.CloseIdleConnections, nil
}

func gatewayStatus(err error) string {
	var untrusted *tls.CertificateVerificationError
	if errors.Is(err, errCertificate) || errors.As(err, &untrusted) {
		return "FNOS_CERT_CHANGED"
	}
	return gatewayUnavailable
}

// Login runs only on an explicit binding submission. One access check, one
// initialization request, at most one music login. Never retry or fall back.
func (g DesktopGateway) Login(ctx context.Context, code string, payload []byte) (json.RawMessage, string) {
	if strings.TrimSpace(code) == "" || len(code) > 1024 {
		return nil, "FNOS_ACCESS_REQUIRED"
	}
	client, target, closeFn, err := g.client(code)
	if err != nil {
		return nil, gatewayStatus(err)
	}
	defer closeFn()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.Origin+"/access_code_verify", nil)
	if err != nil {
		return nil, gatewayUnavailable
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, gatewayStatus(err)
	}
	if status := checkAccessResponse(resp); status != "" {
		return nil, status
	}
	// Reuse the existing signed request adapter but never its port discovery,
	// proxy settings, transports or fallback to the Unix socket.
	cfg := ConfigFromEnv()
	upstream := &UpstreamClient{apiBase: "/music/api/v1", signer: NewSigner(cfg.SigningPrefix, cfg.ClientKey)}
	call := func(id string, body []byte) (json.RawMessage, string) {
		var route Route
		for _, r := range StableRoutes() {
			if r.ID == id {
				route = r
				break
			}
		}
		if route.ID == "" {
			return nil, musicUnavailable
		}
		incoming := &http.Request{Header: make(http.Header)}
		if body != nil {
			incoming.Header.Set("Content-Type", "application/json")
		}
		response, e := upstream.do(ctx, incoming, route, route.UpstreamPath, nil, body, target, client, false)
		if e != nil {
			return nil, gatewayStatus(e)
		}
		defer response.Body.Close()
		if response.StatusCode == 429 {
			return nil, "FNOS_ACCESS_LIMIT"
		}
		raw, e := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
		if e != nil || len(raw) > 1<<20 || response.StatusCode >= 300 && response.StatusCode < 400 {
			return nil, musicUnavailable
		}
		var envelope upstreamEnvelope
		if json.Unmarshal(raw, &envelope) != nil || len(envelope.Code) == 0 || string(envelope.Code) == "null" {
			return nil, musicUnavailable
		}
		_, result := normalizeUpstreamJSON(response.StatusCode, raw, "")
		switch v := result.(type) {
		case successResponse:
			if id == "system.initialization" {
				var info struct{ Initialized *bool }
				if json.Unmarshal(v.Data, &info) != nil || info.Initialized != nil && !*info.Initialized {
					return nil, musicUnavailable
				}
			}
			return v.Data, ""
		case errorResponse:
			if id == "auth.login.password" {
				switch v.Error.Code {
				case "UPSTREAM_120001", "UPSTREAM_120002", "UPSTREAM_120003":
					return nil, v.Error.Code
				}
			}
		}
		return nil, musicUnavailable
	}
	if _, status := call("system.initialization", nil); status != "" {
		return nil, status
	}
	return call("auth.login.password", payload)
}

func checkAccessResponse(resp *http.Response) string {
	gateData, readErr := io.ReadAll(io.LimitReader(resp.Body, 64*1024+1))
	resp.Body.Close()
	switch resp.StatusCode {
	case 401, 403:
		return "FNOS_ACCESS_INVALID"
	case 429:
		return "FNOS_ACCESS_LIMIT"
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || readErr != nil || len(gateData) > 64*1024 {
		return gatewayUnavailable
	}
	// fnOS may return an empty 2xx response or a JSON status. This check
	// alone never authenticates a user: a valid music session is required.
	switch strings.ToLower(strings.TrimSpace(string(gateData))) {
	case "", "ok", "true", "0", "200":
		return ""
	case "false":
		return "FNOS_ACCESS_INVALID"
	}

	var check struct {
		OK      *bool
		Success *bool
		Code    json.RawMessage
	}
	if json.Unmarshal(gateData, &check) != nil {
		return gatewayUnavailable
	}
	if check.OK == nil && check.Success == nil && len(check.Code) == 0 {
		return gatewayUnavailable
	}
	if check.OK != nil && !*check.OK || check.Success != nil && !*check.Success {
		return "FNOS_ACCESS_INVALID"
	}
	if len(check.Code) > 0 {
		value, ok := parseCode(check.Code)
		if !ok || string(check.Code) == "null" {
			return gatewayUnavailable
		}
		if value == 429 {
			return "FNOS_ACCESS_LIMIT"
		}
		if value != 0 && value != 200 {
			return "FNOS_ACCESS_INVALID"
		}
	}
	return ""
}
