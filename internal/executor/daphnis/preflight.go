package daphnis

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
)

func (cfg Config) preflightTarget(env runtimeEnv, policy executor.Policy) string {
	if cfg.PreflightTargetURL != "" {
		return cfg.PreflightTargetURL
	}
	provider, _ := resolveProviderAndModel(cfg, env, policy)
	switch provider {
	case "mimo":
		return env.lookup("MIMO_BASE_URL")
	case "deepseek":
		return env.lookup("DEEPSEEK_BASE_URL")
	}
	if u := env.lookup("DEEPSEEK_BASE_URL"); u != "" {
		return u
	}
	return env.lookup("MIMO_BASE_URL")
}

func (cfg Config) checkConnectivity(ctx context.Context, env runtimeEnv, policy executor.Policy) error {
	if !enabled(cfg.PreflightEnabled) {
		return nil
	}
	timeout := cfg.PreflightTimeout
	if timeout == 0 {
		timeout = defaultPreflightTimeout
	}
	authSource := cfg.AuthSource
	if authSource == "" && env.authKey == "" {
		authSource = cfg.authSource()
	}
	if authSource != "" {
		if parsed, err := readDotEnv(authSource); err == nil {
			for _, k := range []string{"LLM_PROVIDER", "LLM_MODEL", "DEEPSEEK_BASE_URL", "MIMO_BASE_URL"} {
				v := parsed[k]
				if v == "" {
					continue
				}
				if k == "LLM_PROVIDER" && !validProvider(v) {
					continue
				}
				if (k == "DEEPSEEK_BASE_URL" || k == "MIMO_BASE_URL") && !validBaseURL(v) {
					continue
				}
				if _, exists := env.dotEnv[k]; !exists {
					env.dotEnv[k] = v
				}
			}
		}
	}
	target := cfg.preflightTarget(env, policy)
	if target == "" {
		return executionError(executor.FailureEnvError, "Daphnis preflight target URL is unavailable; configure provider base URL or disable preflight")
	}
	u, err := url.Parse(target)
	if err != nil || u.User != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return executionError(executor.FailureEnvError, "Daphnis preflight target must be an HTTP(S) URL without credentials")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	proxy := proxyFor(u, env.base)
	if err := cfg.connect(ctx, u, proxy); err != nil {
		route := "direct connection"
		if proxy != nil {
			route = "configured proxy"
		}
		return executionError(executor.FailureEnvError,
			fmt.Sprintf("Daphnis upstream preflight via %s failed (%s). Check connectivity, proxy settings, and TLS trust.", route, err))
	}
	return nil
}

func proxyFor(target *url.URL, env map[string]string) *url.URL {
	if bypassProxy(target, env["NO_PROXY"]) {
		return nil
	}
	key := "HTTP_PROXY"
	if target.Scheme == "https" {
		key = "HTTPS_PROXY"
	}
	value := env[key]
	if value == "" {
		value = env["ALL_PROXY"]
	}
	if value == "" {
		return nil
	}
	proxy, _ := url.Parse(value)
	return proxy
}

func bypassProxy(target *url.URL, noProxy string) bool {
	host := strings.ToLower(strings.TrimSuffix(target.Hostname(), "."))
	port := endpointPort(target)
	ip := net.ParseIP(host)
	for entry := range strings.SplitSeq(strings.ToLower(noProxy), ",") {
		entry = strings.TrimSpace(entry)
		if entry == "*" {
			return true
		}
		if _, network, err := net.ParseCIDR(entry); err == nil {
			if network.Contains(ip) {
				return true
			}
			continue
		}
		if h, p, err := net.SplitHostPort(entry); err == nil {
			if p != port {
				continue
			}
			entry = h
		}
		entry = strings.TrimSuffix(strings.Trim(entry, "[]"), ".")
		if entry == "" {
			continue
		}
		entry = strings.TrimPrefix(strings.TrimPrefix(entry, "*."), ".")
		if host == entry || (ip == nil && strings.HasSuffix(host, "."+entry)) {
			return true
		}
	}
	return false
}

func endpointPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch u.Scheme {
	case "https":
		return "443"
	case "socks5", "socks5h":
		return "1080"
	default:
		return "80"
	}
}

func (cfg Config) connect(ctx context.Context, target, proxy *url.URL) error {
	endpoint := target
	if proxy != nil {
		endpoint = proxy
	}
	dial := cfg.PreflightDialer
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	conn, err := dial(ctx, "tcp", net.JoinHostPort(endpoint.Hostname(), endpointPort(endpoint)))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("TCP connection")
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	tunnel := conn
	stage := func(description string) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
			return context.DeadlineExceeded
		}
		return errors.New(description)
	}
	if proxy != nil {
		if proxy.Scheme == "https" {
			secured, err := cfg.handshakeTLS(ctx, tunnel, proxy.Hostname())
			if err != nil {
				return stage("proxy TLS handshake")
			}
			tunnel = secured
		}
		address := net.JoinHostPort(target.Hostname(), endpointPort(target))
		switch proxy.Scheme {
		case "http", "https":
			connect := http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: address}, Host: address}
			if err := connect.Write(tunnel); err != nil {
				return stage("write HTTP CONNECT request")
			}
			reader := bufio.NewReader(io.LimitReader(tunnel, 64<<10))
			response, err := http.ReadResponse(reader, &connect)
			if err != nil {
				return stage("read HTTP CONNECT response")
			}
			if response.StatusCode != http.StatusOK {
				return fmt.Errorf("HTTP CONNECT returned %d", response.StatusCode)
			}
		case "socks5", "socks5h":
			if err := connectSOCKS(tunnel, target); err != nil {
				return stage("SOCKS5 proxy handshake")
			}
		}
	}
	if target.Scheme == "https" {
		if _, err := cfg.handshakeTLS(ctx, tunnel, target.Hostname()); err != nil {
			return stage("upstream TLS handshake")
		}
	}
	return nil
}

func (cfg Config) handshakeTLS(ctx context.Context, conn net.Conn, host string) (*tls.Conn, error) {
	tunnel := tls.Client(conn, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12, RootCAs: cfg.preflightRootCAs})
	return tunnel, tunnel.HandshakeContext(ctx)
}

func connectSOCKS(conn net.Conn, target *url.URL) error {
	if _, err := conn.Write([]byte{5, 1, 0}); err != nil {
		return err
	}
	var reply [4]byte
	if _, err := io.ReadFull(conn, reply[:2]); err != nil {
		return err
	}
	if reply[0] != 5 || reply[1] != 0 {
		return errors.New("SOCKS5 did not accept anonymous authentication")
	}
	host := target.Hostname()
	port, err := strconv.ParseUint(endpointPort(target), 10, 16)
	if err != nil || len(host) > 255 {
		return errors.New("invalid SOCKS5 destination")
	}
	request := []byte{5, 1, 0}
	if ip := net.ParseIP(host); ip.To4() != nil {
		request = append(append(request, 1), ip.To4()...)
	} else if ip != nil {
		request = append(append(request, 4), ip.To16()...)
	} else {
		request = append(append(request, 3, byte(len(host))), host...)
	}
	request = binary.BigEndian.AppendUint16(request, uint16(port))
	if _, err := io.Copy(conn, bytes.NewReader(request)); err != nil {
		return err
	}
	if _, err := io.ReadFull(conn, reply[:]); err != nil {
		return err
	}
	if reply[0] != 5 || reply[1] != 0 {
		return errors.New("SOCKS5 rejected the destination")
	}
	size := 0
	switch reply[3] {
	case 1:
		size = net.IPv4len
	case 4:
		size = net.IPv6len
	case 3:
		if _, err := io.ReadFull(conn, reply[:1]); err != nil {
			return err
		}
		size = int(reply[0])
	default:
		return errors.New("invalid SOCKS5 reply")
	}
	_, err = io.CopyN(io.Discard, conn, int64(size+2))
	return err
}
