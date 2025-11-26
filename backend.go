package main

import (
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/net/proxy"
)

type BackendParams struct {
	Address  string `json:"address"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
}

type BackendBuilder func(params BackendParams, base proxy.Dialer) (proxy.Dialer, error)

func defaultBackendRegistry() map[string]BackendBuilder {
	return map[string]BackendBuilder{
		"direct": func(_ BackendParams, base proxy.Dialer) (proxy.Dialer, error) { return base, nil },
		"socks5": newSocks5Dialer,
		"ssh":    newSSHDialer,
	}
}

func newSocks5Dialer(params BackendParams, base proxy.Dialer) (proxy.Dialer, error) {
	var auth *proxy.Auth
	if params.Username != "" {
		auth = &proxy.Auth{User: params.Username, Password: params.Password}
	}
	if params.Address == "" {
		return nil, errors.New("socks5 backend missing address")
	}
	return proxy.SOCKS5("tcp", params.Address, auth, base)
}

type sshDialer struct {
	base   proxy.Dialer
	params BackendParams
}

func newSSHDialer(params BackendParams, base proxy.Dialer) (proxy.Dialer, error) {
	if params.Address == "" || params.Username == "" {
		return nil, errors.New("ssh backend missing address or username")
	}
	return &sshDialer{base: base, params: params}, nil
}

func (d *sshDialer) Dial(network, addr string) (net.Conn, error) {
	upstream, err := d.base.Dial("tcp", d.params.Address)
	if err != nil {
		return nil, err
	}
	cfg := &ssh.ClientConfig{
		User: d.params.Username,
		Auth: []ssh.AuthMethod{ssh.Password(d.params.Password)},
		HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			// auto-accept host key and log fingerprint for traceability
			log.Printf("ssh: accepting host key for %s (%s) fingerprint %s", hostname, remote.String(), ssh.FingerprintSHA256(key))
			return nil
		},
		Timeout: 10 * time.Second,
	}
	clientConn, chans, reqs, err := ssh.NewClientConn(upstream, d.params.Address, cfg)
	if err != nil {
		upstream.Close()
		return nil, err
	}
	client := ssh.NewClient(clientConn, chans, reqs)
	return client.Dial(network, addr)
}

func normalizeBackendType(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

func resolveBackend(builder map[string]BackendBuilder, backendType string) (BackendBuilder, error) {
	bt := normalizeBackendType(backendType)
	if bt == "" {
		bt = "direct"
	}
	if b, ok := builder[bt]; ok {
		return b, nil
	}
	return nil, fmt.Errorf("unsupported backend type %s", backendType)
}
