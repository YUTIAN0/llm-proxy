package proxy

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/llm-proxy/config"
	"golang.org/x/net/proxy"
)

var (
	proxyMu         sync.RWMutex
	proxyCfg        config.ProxyConfig
	skipVerify      bool
	proxyEnabled    bool
	sharedTransport *http.Transport
	sharedClients   = make(map[time.Duration]*http.Client)
)

// Init sets up the shared upstream transport based on proxy config.
func Init(pcfg config.ProxyConfig) {
	proxyMu.Lock()
	defer proxyMu.Unlock()

	proxyCfg = pcfg
	rebuildTransportLocked()
}

// rebuildTransportLocked rebuilds the shared transport; caller must hold proxyMu.
func rebuildTransportLocked() {
	if sharedTransport != nil {
		sharedTransport.CloseIdleConnections()
	}
	tr := &http.Transport{
		MaxIdleConns:        200,
		MaxIdleConnsPerHost: 100,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
		ForceAttemptHTTP2:   true,
	}
	sharedClients = make(map[time.Duration]*http.Client)
	if skipVerify {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	proxyEnabled = false
	if proxyCfg.Enabled && proxyCfg.Type == "socks5" && proxyCfg.Addr != "" {
		var auth *proxy.Auth
		if proxyCfg.Username != "" || proxyCfg.Password != "" {
			auth = &proxy.Auth{
				User:     proxyCfg.Username,
				Password: proxyCfg.Password,
			}
		}
		if dialer, err := proxy.SOCKS5("tcp", proxyCfg.Addr, auth, proxy.Direct); err == nil {
			tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				type contextDialer interface {
					DialContext(ctx context.Context, network, addr string) (net.Conn, error)
				}
				if cd, ok := dialer.(contextDialer); ok {
					return cd.DialContext(ctx, network, addr)
				}
				return dialer.Dial(network, addr)
			}
			proxyEnabled = true
		}
	}
	sharedTransport = tr
}

// GetClient returns the proxy client if configured, otherwise nil (use default)
func GetClient() *http.Client {
	proxyMu.RLock()
	defer proxyMu.RUnlock()
	if !proxyEnabled || sharedTransport == nil {
		return nil
	}
	return &http.Client{Transport: sharedTransport}
}

// SetVerifySSL controls whether upstream TLS certificates are verified.
// When verify is false, TLS verification is skipped (InsecureSkipVerify=true).
func SetVerifySSL(verify bool) {
	proxyMu.Lock()
	defer proxyMu.Unlock()
	if skipVerify == !verify {
		return
	}
	skipVerify = !verify
	rebuildTransportLocked()
}

// GetClientWithTimeout returns an HTTP client with the given timeout.
// All clients share a single transport (proxy + TLS settings) so connections
// are pooled and not leaked per request.
func GetClientWithTimeout(timeout time.Duration) *http.Client {
	proxyMu.RLock()
	tr := sharedTransport
	if tr != nil {
		if client := sharedClients[timeout]; client != nil {
			proxyMu.RUnlock()
			return client
		}
	}
	proxyMu.RUnlock()

	proxyMu.Lock()
	defer proxyMu.Unlock()
	if sharedTransport == nil {
		rebuildTransportLocked()
	}
	if client := sharedClients[timeout]; client != nil {
		return client
	}
	client := &http.Client{Transport: sharedTransport, Timeout: timeout}
	if sharedClients == nil {
		sharedClients = make(map[time.Duration]*http.Client)
	}
	sharedClients[timeout] = client
	return client
}

// CloseIdleConnections closes pooled idle upstream connections. Called during
// config reload and graceful shutdown.
func CloseIdleConnections() {
	proxyMu.Lock()
	tr := sharedTransport
	proxyMu.Unlock()
	if tr != nil {
		tr.CloseIdleConnections()
	}
}

// IsEnabled returns true if proxy is configured and enabled
func IsEnabled() bool {
	proxyMu.RLock()
	defer proxyMu.RUnlock()
	return proxyEnabled
}
