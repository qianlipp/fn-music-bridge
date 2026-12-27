package service

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"yinqiao/api/desktop"
)

func (c Config) desktop() desktop.Gateway {
	return desktop.Gateway{Origin: c.GatewayOrigin, SPKI: c.GatewayPin}
}

func (c Config) validateDesktop() error {
	if c.ManagementOrigin != "" {
		u, err := url.Parse(c.ManagementOrigin)
		if err != nil || u.Hostname() == "" || u.User != nil || c.ManagementOrigin != "https://"+u.Host ||
			strings.ContainsAny(u.Host, "*,") || strings.HasSuffix(u.Host, ":") {
			return errors.New("YINQIAO_MANAGEMENT_ORIGIN must be one exact HTTPS origin")
		}
	}
	if c.GatewayOrigin != "" || c.GatewayPin != "" {
		return c.desktop().Validate()
	}
	return nil
}

// Accept the exact external origin only from a trusted same-host proxy.
// Never derive trust from forwarded headers. Direct access requires TLS.
func (s *Server) managementOrigin(r *http.Request) string {
	if s.config.ManagementOrigin != "" {
		peer, _, err := net.SplitHostPort(r.RemoteAddr)
		if err == nil && net.ParseIP(peer).IsLoopback() {
			return s.config.ManagementOrigin
		}
	} else if r.TLS != nil {
		return "https://" + r.Host
	}
	return ""
}

func (s *Server) trustedDesktop(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	sites := r.Header.Values("Sec-Fetch-Site")
	return len(origins) == 1 && origins[0] != "" && origins[0] == s.managementOrigin(r) &&
		(len(sites) == 0 || len(sites) == 1 && sites[0] == "same-origin")
}

// Access-bound sessions must not be replayed to a remote API or a redirect,
// including after restarting with different settings.
func (c *apiClient) restrictToLocalAPI() error {
	target, err := url.Parse(c.baseURL)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") ||
		(target.Hostname() != "127.0.0.1" && target.Hostname() != "::1") ||
		target.User != nil || target.RawQuery != "" || target.Fragment != "" {
		return errors.New("access-code binding requires a loopback YINQIAO_API_URL")
	}
	for _, client := range []*http.Client{c.client, c.streamClient} {
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		tr := http.DefaultTransport.(*http.Transport).Clone()
		if current, ok := client.Transport.(*http.Transport); ok {
			tr = current.Clone()
		}
		tr.Proxy = nil
		client.Transport = tr
	}
	return nil
}

// This is reachable only from the administrator's explicit binding request.
// Do not pass the access code to the TCP API, logger, or credential store.
func (s *Server) bindDesktop(request *http.Request, username, password, access string) error {
	if s.config.GatewayOrigin == "" {
		return &apiError{400, "FNOS_ACCESS_DISABLED", "未配置设备访问码网关"}
	}
	if !s.trustedDesktop(request) {
		return &apiError{403, "DESKTOP_ORIGIN_REQUIRED", "请从受信任的 HTTPS 管理页绑定"}
	}
	if !s.bindLock.TryLock() {
		return &apiError{409, "BINDING_BUSY", "正在验证，请稍后再试"}
	}
	defer s.bindLock.Unlock()
	ctx, cancel := context.WithTimeout(request.Context(), 18*time.Second)
	defer cancel()
	data, err := json.Marshal(loginPayload(username, password, deviceID(username, s.auth.vault.key)))
	if err != nil {
		return &apiError{400, "INVALID_INPUT", "输入格式错误"}
	}
	raw, code := s.config.desktop().Login(ctx, access, data)
	if code != "" {
		status := http.StatusBadGateway
		switch code {
		case "FNOS_ACCESS_REQUIRED":
			status = 400
		case "FNOS_ACCESS_INVALID", "UPSTREAM_120002":
			status = 401
		case "FNOS_ACCESS_LIMIT", "UPSTREAM_120003":
			status = 429
		}
		return &apiError{status, code, "本机网关或音乐账号验证失败"}
	}
	var result loginResult
	if json.Unmarshal(raw, &result) != nil || strings.TrimSpace(result.UserToken) == "" {
		return &apiError{502, "FNOS_MUSIC_UNAVAILABLE", "未收到有效的音乐会话"}
	}
	if err := s.auth.vault.putBound(username, password, result.UserToken, result.User); err != nil {
		return &apiError{500, "CREDENTIAL_STORE_ERROR", "保存加密音乐会话失败"}
	}
	s.forgetProtocolSessions(username)
	return nil
}
