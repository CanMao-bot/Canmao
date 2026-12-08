package ai

import (
	"net/http"
	"net/url"
	"time"
)

// Preserve the default dial/TLS timeouts and HTTP/2 support for proxy requests.
func httpClientFor(proxy string, timeout time.Duration) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ForceAttemptHTTP2 = true
	tr.MaxIdleConnsPerHost = 8
	tr.IdleConnTimeout = 30 * time.Second
	if proxy != "" {
		pu, err := url.Parse(proxy)
		if err != nil {
			tr.Proxy = func(*http.Request) (*url.URL, error) { return nil, err }
		} else {
			tr.Proxy = http.ProxyURL(pu)
		}
	}
	return &http.Client{Timeout: timeout, Transport: tr}
}

// Each configured proxy reuses a bounded connection pool instead of creating
// and abandoning a transport on every Agent iteration. Pinned requests keep
// using their original proxy even when the provider is switched concurrently.
func (c *Client) clientForProxy(proxy string) *http.Client {
	if proxy == "" {
		return c.http
	}
	c.clientMu.Lock()
	defer c.clientMu.Unlock()
	if c.proxyClients == nil {
		c.proxyClients = make(map[string]*http.Client)
	}
	if client := c.proxyClients[proxy]; client != nil {
		return client
	}
	if len(c.proxyClients) >= 8 {
		for key, client := range c.proxyClients {
			client.CloseIdleConnections()
			delete(c.proxyClients, key)
			break
		}
	}
	client := httpClientFor(proxy, time.Duration(c.cfg.Timeout)*time.Second)
	c.proxyClients[proxy] = client
	return client
}

// An interrupted pooled connection must not be selected again on recovery.
// Clone only the transport, preserving route, TLS validation, and client policy;
// the recovery transport is private to this request and always closed afterwards.
func freshModelClient(client *http.Client) (*http.Client, func()) {
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	if tr, ok := transport.(*http.Transport); ok {
		fresh := tr.Clone()
		fresh.DisableKeepAlives = true
		copy := *client
		copy.Transport = fresh
		return &copy, fresh.CloseIdleConnections
	}
	return client, func() {}
}
