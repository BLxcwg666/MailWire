package netx

import (
	"fmt"
	"net"
	"time"

	"mailwire/internal/config"

	"golang.org/x/net/proxy"
)

func NewDialer(cfg *config.SOCKS5) (proxy.Dialer, error) {
	base := &net.Dialer{Timeout: 15 * time.Second}
	if cfg == nil || !cfg.Enabled {
		return base, nil
	}

	host := cfg.Host
	if host == "" {
		return nil, fmt.Errorf("socks5 host is required")
	}
	port := cfg.Port
	if port == 0 {
		port = 1080
	}

	var auth *proxy.Auth
	if cfg.User != "" || cfg.Pass != "" {
		auth = &proxy.Auth{User: cfg.User, Password: cfg.Pass}
	}

	return proxy.SOCKS5("tcp", fmt.Sprintf("%s:%d", host, port), auth, base)
}
