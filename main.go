package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/biter777/countries"
	"golang.org/x/net/proxy"
	"gopkg.in/yaml.v3"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

//go:embed web/*
var webFS embed.FS

type Config struct {
	Listen      string       `yaml:"listen"`
	AdminListen string       `yaml:"admin_listen"`
	Database    DatabaseConf `yaml:"database"`
	GFWSocks5   Socks5Conf   `yaml:"gfw_socks5"`
	ExitIP      ExitIPConf   `yaml:"exit_ip"`
	Countries   []string     `yaml:"enabled_countries"`
}

type DatabaseConf struct {
	Path string `yaml:"path"`
}

type Socks5Conf struct {
	Address  string `yaml:"address"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

type ExitIPConf struct {
	Interval string   `yaml:"interval"`
	APIs     []string `yaml:"apis"`
}

type UserBackend struct {
	ID            uint   `gorm:"primaryKey" json:"id"`
	Username      string `gorm:"uniqueIndex;size:128" json:"username"`
	Password      string `gorm:"size:256" json:"password"`
	Group         string `gorm:"size:32" json:"group,omitempty"`
	BackendType   string `gorm:"size:64" json:"backendType,omitempty"`
	BackendParams string `gorm:"type:text" json:"backendParams,omitempty"`
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

type ExitIPState struct {
	mu         sync.RWMutex
	IP         string    `json:"ip"`
	Source     string    `json:"source"`
	CheckedAt  time.Time `json:"checked_at"`
	LastError  string    `json:"last_error,omitempty"`
	Interval   time.Duration
	APIList    []string
	httpClient *http.Client
}

type CountryOption struct {
	Name string `json:"name"`
	Code string `json:"code"`
}

type App struct {
	cfg        *Config
	db         *gorm.DB
	baseDialer proxy.Dialer
	exitIP     *ExitIPState
	backends   map[string]BackendBuilder
	countries  []CountryOption
	codeLookup map[string]string
}

func loadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	if cfg.Listen == "" {
		cfg.Listen = ":1080"
	}
	if cfg.AdminListen == "" {
		cfg.AdminListen = "127.0.0.1:8080"
	}
	if cfg.Database.Path == "" {
		cfg.Database.Path = "./data/proxy.db"
	}
	return &cfg, nil
}

func initDB(dbPath string) (*gorm.DB, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, err
	}
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	if err != nil {
		return nil, err
	}
	if err := db.AutoMigrate(&UserBackend{}); err != nil {
		return nil, err
	}
	return db, nil
}

func newBaseDialer(cfg Socks5Conf) (proxy.Dialer, error) {
	var auth *proxy.Auth
	if cfg.Username != "" {
		auth = &proxy.Auth{User: cfg.Username, Password: cfg.Password}
	}
	return proxy.SOCKS5("tcp", cfg.Address, auth, proxy.Direct)
}

func newExitIPState(cfg ExitIPConf) (*ExitIPState, error) {
	if len(cfg.APIs) == 0 {
		return nil, errors.New("exit_ip.apis is required")
	}
	interval := 5 * time.Minute
	if cfg.Interval != "" {
		d, err := time.ParseDuration(cfg.Interval)
		if err != nil {
			return nil, err
		}
		interval = d
	}
	return &ExitIPState{
		APIList:    cfg.APIs,
		Interval:   interval,
		httpClient: &http.Client{Timeout: 10 * time.Second},
	}, nil
}

func (s *ExitIPState) refreshOnce(ctx context.Context) {
	for _, api := range s.APIList {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, api, nil)
		if err != nil {
			s.setError(err)
			continue
		}
		resp, err := s.httpClient.Do(req)
		if err != nil {
			s.setError(err)
			continue
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<10))
		resp.Body.Close()
		if err != nil {
			s.setError(err)
			continue
		}
		ip := strings.TrimSpace(string(body))
		if ip != "" && resp.StatusCode == http.StatusOK {
			s.setSuccess(ip, api)
			return
		}
		s.setError(fmt.Errorf("api %s returned %s", api, resp.Status))
	}
}

func (s *ExitIPState) setSuccess(ip, source string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.IP = ip
	s.Source = source
	s.CheckedAt = time.Now()
	s.LastError = ""
}

func (s *ExitIPState) setError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.LastError = err.Error()
	s.CheckedAt = time.Now()
}

func (s *ExitIPState) start(ctx context.Context) {
	s.refreshOnce(ctx)
	ticker := time.NewTicker(s.Interval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.refreshOnce(ctx)
			}
		}
	}()
}

func (s *ExitIPState) snapshot() ExitIPState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return ExitIPState{
		IP:        s.IP,
		Source:    s.Source,
		CheckedAt: s.CheckedAt,
		LastError: s.LastError,
		Interval:  s.Interval,
		APIList:   append([]string{}, s.APIList...),
	}
}

func main() {
	cfg, err := loadConfig("config.yaml")
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	countriesOpt, codeMap := normalizeCountries(cfg.Countries)
	db, err := initDB(cfg.Database.Path)
	if err != nil {
		log.Fatalf("init db: %v", err)
	}
	baseDialer, err := newBaseDialer(cfg.GFWSocks5)
	if err != nil {
		log.Fatalf("init gfw socks5 dialer: %v", err)
	}
	exitState, err := newExitIPState(cfg.ExitIP)
	if err != nil {
		log.Fatalf("init exit ip: %v", err)
	}
	app := &App{
		cfg:        cfg,
		db:         db,
		baseDialer: baseDialer,
		exitIP:     exitState,
		backends:   defaultBackendRegistry(),
		countries:  countriesOpt,
		codeLookup: codeMap,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	app.exitIP.start(ctx)

	go func() {
		if err := app.startAdminServer(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("admin server error: %v", err)
		}
	}()

	if err := app.startProxyServer(ctx); err != nil {
		log.Fatalf("proxy server error: %v", err)
	}
}

func (a *App) startAdminServer() error {
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.FS(webFS)))
	mux.HandleFunc("/api/users", a.handleUsers)
	mux.HandleFunc("/api/users/", a.handleUserByName)
	mux.HandleFunc("/api/exit-ip", a.handleExitIP)
	mux.HandleFunc("/api/countries", a.handleCountries)
	mux.HandleFunc("/openapi.json", a.handleOpenAPI)
	srv := &http.Server{
		Addr:    a.cfg.AdminListen,
		Handler: loggingMiddleware(mux),
	}
	log.Printf("admin/api server listening on %s", a.cfg.AdminListen)
	return srv.ListenAndServe()
}

func (a *App) handleUsers(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		var users []UserBackend
		if err := a.db.Find(&users).Error; err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, users)
	case http.MethodPost:
		var u UserBackend
		if err := json.NewDecoder(r.Body).Decode(&u); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if u.Username == "" {
			http.Error(w, "username required", http.StatusBadRequest)
			return
		}
		err := a.db.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "username"}},
			DoUpdates: clause.AssignmentColumns([]string{"password", "group", "backend_type", "backend_params", "updated_at"}),
		}).Create(&u).Error
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, u)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (a *App) handleUserByName(w http.ResponseWriter, r *http.Request) {
	username := strings.TrimPrefix(r.URL.Path, "/api/users/")
	username, _ = url.PathUnescape(username)
	if username == "" {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet:
		var u UserBackend
		if err := a.db.Where("username = ?", username).First(&u).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				http.NotFound(w, r)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, u)
	case http.MethodPut:
		var payload UserBackend
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var existing UserBackend
		if err := a.db.Where("username = ?", username).First(&existing).Error; err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if payload.Password != "" {
			existing.Password = payload.Password
		}
		if payload.Group != "" {
			existing.Group = payload.Group
		}
		if payload.BackendType != "" {
			existing.BackendType = payload.BackendType
		}
		if payload.BackendParams != "" {
			existing.BackendParams = payload.BackendParams
		}
		if err := a.db.Save(&existing).Error; err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, existing)
	case http.MethodDelete:
		if err := a.db.Where("username = ?", username).Delete(&UserBackend{}).Error; err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (a *App) handleExitIP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, a.exitIP.snapshot())
}

func (a *App) handleCountries(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, a.countries)
}

func (a *App) handleOpenAPI(w http.ResponseWriter, r *http.Request) {
	spec := map[string]any{
		"openapi": "3.0.0",
		"info": map[string]any{
			"title":   "co-proxy admin API",
			"version": "0.1.0",
		},
		"paths": map[string]any{
			"/api/users": map[string]any{
				"get": map[string]any{
					"summary":     "List users",
					"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
					"operationId": "listUsers",
				},
				"post": map[string]any{
					"summary":     "Create or update user",
					"requestBody": map[string]any{"required": true},
					"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
					"operationId": "createUser",
				},
			},
			"/api/users/{username}": map[string]any{
				"get": map[string]any{
					"summary":     "Get user",
					"parameters":  []map[string]any{{"name": "username", "in": "path", "required": true}},
					"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
					"operationId": "getUser",
				},
				"put": map[string]any{
					"summary":     "Update user",
					"parameters":  []map[string]any{{"name": "username", "in": "path", "required": true}},
					"requestBody": map[string]any{"required": true},
					"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
					"operationId": "updateUser",
				},
				"delete": map[string]any{
					"summary":     "Delete user",
					"parameters":  []map[string]any{{"name": "username", "in": "path", "required": true}},
					"responses":   map[string]any{"204": map[string]any{"description": "Deleted"}},
					"operationId": "deleteUser",
				},
			},
			"/api/exit-ip": map[string]any{
				"get": map[string]any{
					"summary":     "Get exit IP",
					"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
					"operationId": "exitIP",
				},
			},
			"/api/countries": map[string]any{
				"get": map[string]any{
					"summary":     "List enabled countries (name and code)",
					"responses":   map[string]any{"200": map[string]any{"description": "OK"}},
					"operationId": "listCountries",
				},
			},
		},
	}
	writeJSON(w, spec)
}

func (a *App) startProxyServer(ctx context.Context) error {
	ln, err := net.Listen("tcp", a.cfg.Listen)
	if err != nil {
		return err
	}
	log.Printf("proxy server listening on %s", a.cfg.Listen)
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			log.Printf("accept error: %v", err)
			continue
		}
		go a.handleProxyConn(conn)
	}
}

func (a *App) handleProxyConn(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	buf := make([]byte, 1)
	n, err := conn.Read(buf)
	if err != nil {
		return
	}
	first := buf[0]
	br := bufio.NewReader(io.MultiReader(bytes.NewReader(buf[:n]), conn))
	_ = conn.SetDeadline(time.Time{})

	switch first {
	case 0x05:
		a.handleSocks5(br, conn)
	case 0x04:
		a.handleSocks4a(br, conn)
	default:
		a.handleHTTP(br, conn)
	}
}

func (a *App) handleSocks5(br *bufio.Reader, conn net.Conn) {
	ver, _ := br.ReadByte()
	if ver != 0x05 {
		return
	}
	nMethods, err := br.ReadByte()
	if err != nil {
		return
	}
	methods := make([]byte, int(nMethods))
	if _, err := io.ReadFull(br, methods); err != nil {
		return
	}
	// require username/password
	if _, err := conn.Write([]byte{0x05, 0x02}); err != nil {
		return
	}
	username, password, err := readSocks5Credentials(br)
	if err != nil {
		conn.Write([]byte{0x01, 0x01})
		return
	}
	_, dialer, err := a.authorizeAndDialer(username, password)
	if err != nil {
		conn.Write([]byte{0x01, 0x01})
		return
	}
	if _, err := conn.Write([]byte{0x01, 0x00}); err != nil {
		return
	}
	if err := a.forwardSocks5(br, conn, dialer); err != nil {
		log.Printf("socks5 forward error: %v", err)
	}
}

func readSocks5Credentials(br *bufio.Reader) (string, string, error) {
	ver, err := br.ReadByte()
	if err != nil {
		return "", "", err
	}
	if ver != 0x01 {
		return "", "", errors.New("unsupported auth version")
	}
	ulen, err := br.ReadByte()
	if err != nil {
		return "", "", err
	}
	username := make([]byte, int(ulen))
	if _, err := io.ReadFull(br, username); err != nil {
		return "", "", err
	}
	plen, err := br.ReadByte()
	if err != nil {
		return "", "", err
	}
	password := make([]byte, int(plen))
	if _, err := io.ReadFull(br, password); err != nil {
		return "", "", err
	}
	return string(username), string(password), nil
}

func (a *App) forwardSocks5(br *bufio.Reader, conn net.Conn, dialer proxy.Dialer) error {
	header := make([]byte, 4)
	if _, err := io.ReadFull(br, header); err != nil {
		return err
	}
	if header[0] != 0x05 || header[1] != 0x01 {
		conn.Write([]byte{0x05, 0x07, 0x00, 0x01})
		return errors.New("only CONNECT supported")
	}
	atyp := header[3]
	var host string
	switch atyp {
	case 0x01:
		addr := make([]byte, 4)
		if _, err := io.ReadFull(br, addr); err != nil {
			return err
		}
		host = net.IP(addr).String()
	case 0x03:
		l, _ := br.ReadByte()
		domain := make([]byte, int(l))
		if _, err := io.ReadFull(br, domain); err != nil {
			return err
		}
		host = string(domain)
	case 0x04:
		addr := make([]byte, 16)
		if _, err := io.ReadFull(br, addr); err != nil {
			return err
		}
		host = net.IP(addr).String()
	default:
		return errors.New("unknown atyp")
	}
	portBuf := make([]byte, 2)
	if _, err := io.ReadFull(br, portBuf); err != nil {
		return err
	}
	port := int(portBuf[0])<<8 | int(portBuf[1])
	target := fmt.Sprintf("%s:%d", host, port)
	remote, err := dialer.Dial("tcp", target)
	if err != nil {
		conn.Write([]byte{0x05, 0x05, 0x00, 0x01})
		return err
	}
	defer remote.Close()
	conn.Write([]byte{0x05, 0x00, 0x00, atyp})
	switch atyp {
	case 0x01:
		conn.Write([]byte{0, 0, 0, 0})
	case 0x03:
		conn.Write([]byte{0})
	case 0x04:
		conn.Write(make([]byte, 16))
	}
	conn.Write([]byte{0, 0})
	pipe(remote, conn)
	return nil
}

func (a *App) handleSocks4a(br *bufio.Reader, conn net.Conn) {
	ver, _ := br.ReadByte()
	if ver != 0x04 {
		return
	}
	cmd, _ := br.ReadByte()
	if cmd != 0x01 {
		conn.Write([]byte{0x00, 0x5B})
		return
	}
	portBuf := make([]byte, 2)
	if _, err := io.ReadFull(br, portBuf); err != nil {
		return
	}
	addrBuf := make([]byte, 4)
	if _, err := io.ReadFull(br, addrBuf); err != nil {
		return
	}
	user, err := br.ReadString(0x00)
	if err != nil {
		return
	}
	user = strings.TrimSuffix(user, "\x00")
	host := net.IP(addrBuf).String()
	if strings.HasPrefix(host, "0.0.0.") {
		domain, err := br.ReadString(0x00)
		if err != nil {
			return
		}
		host = strings.TrimSuffix(domain, "\x00")
	}
	username, password := splitPair(user)
	_, dialer, err := a.authorizeAndDialer(username, password)
	if err != nil {
		conn.Write([]byte{0x00, 0x5B})
		return
	}
	port := int(portBuf[0])<<8 | int(portBuf[1])
	target := fmt.Sprintf("%s:%d", host, port)
	remote, err := dialer.Dial("tcp", target)
	if err != nil {
		conn.Write([]byte{0x00, 0x5B})
		return
	}
	defer remote.Close()
	conn.Write([]byte{0x00, 0x5A, portBuf[0], portBuf[1]})
	conn.Write(addrBuf)
	pipe(remote, conn)
}

func (a *App) handleHTTP(br *bufio.Reader, conn net.Conn) {
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	username, password := parseProxyAuth(req.Header.Get("Proxy-Authorization"))
	_, dialer, err := a.authorizeAndDialer(username, password)
	if err != nil {
		w := bufio.NewWriter(conn)
		fmt.Fprint(w, "HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Basic realm=\"co-proxy\"\r\n\r\n")
		w.Flush()
		return
	}
	req.Header.Del("Proxy-Authorization")
	req.RequestURI = req.RequestURI
	switch req.Method {
	case http.MethodConnect:
		a.handleHTTPCONNECT(req, conn, dialer)
	default:
		a.handleHTTPForward(req, conn, dialer)
	}
}

func (a *App) handleHTTPCONNECT(req *http.Request, clientConn net.Conn, dialer proxy.Dialer) {
	target := req.Host
	if !strings.Contains(target, ":") {
		target += ":443"
	}
	remote, err := dialer.Dial("tcp", target)
	if err != nil {
		fmt.Fprint(clientConn, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	defer remote.Close()
	fmt.Fprint(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n")
	pipe(remote, clientConn)
}

func (a *App) handleHTTPForward(req *http.Request, conn net.Conn, dialer proxy.Dialer) {
	transport := &http.Transport{
		Proxy:               nil,
		DialContext:         func(ctx context.Context, network, addr string) (net.Conn, error) { return dialer.Dial(network, addr) },
		ForceAttemptHTTP2:   false,
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: true}, // proxy only
		DisableCompression:  false,
		DisableKeepAlives:   true,
		MaxIdleConnsPerHost: 2,
	}
	defer transport.CloseIdleConnections()
	if !strings.HasPrefix(req.RequestURI, "http") {
		scheme := "http"
		if req.TLS != nil {
			scheme = "https"
		}
		req.URL = &url.URL{
			Scheme: scheme,
			Host:   req.Host,
			Path:   req.RequestURI,
		}
	} else {
		u, err := url.Parse(req.RequestURI)
		if err != nil {
			fmt.Fprint(conn, "HTTP/1.1 400 Bad Request\r\n\r\n")
			return
		}
		req.URL = u
	}
	req.RequestURI = ""
	resp, err := transport.RoundTrip(req)
	if err != nil {
		fmt.Fprint(conn, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	defer resp.Body.Close()
	resp.Write(conn)
}

func parseProxyAuth(header string) (string, string) {
	if header == "" {
		return "", ""
	}
	const prefix = "Basic "
	if !strings.HasPrefix(header, prefix) {
		return "", ""
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(header, prefix))
	if err != nil {
		return "", ""
	}
	return splitPair(string(raw))
}

func splitPair(s string) (string, string) {
	parts := strings.SplitN(s, ":", 2)
	if len(parts) == 2 {
		return parts[0], parts[1]
	}
	return s, ""
}

func (a *App) authorizeAndDialer(username, password string) (*UserBackend, proxy.Dialer, error) {
	if username == "" {
		return nil, nil, errors.New("missing username")
	}
	var user UserBackend
	if err := a.db.Where("username = ?", username).First(&user).Error; err != nil {
		return nil, nil, err
	}
	if user.Password != password {
		return nil, nil, errors.New("invalid password")
	}
	dialer, err := a.dialerForUser(&user)
	if err != nil {
		return nil, nil, err
	}
	return &user, dialer, nil
}

func (a *App) dialerForUser(u *UserBackend) (proxy.Dialer, error) {
	builder, err := resolveBackend(a.backends, u.BackendType)
	if err != nil {
		return nil, err
	}
	var params BackendParams
	if u.BackendParams != "" {
		_ = json.Unmarshal([]byte(u.BackendParams), &params)
	}
	return builder(params, a.baseDialer)
}

func pipe(a, b net.Conn) {
	go io.Copy(a, b)
	io.Copy(b, a)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("%s %s", r.Method, r.URL.Path)
		next.ServeHTTP(w, r)
	})
}

func normalizeCountries(names []string) ([]CountryOption, map[string]string) {
	if len(names) == 0 {
		return nil, nil
	}
	opts := make([]CountryOption, 0, len(names))
	lookup := make(map[string]string, len(names))
	for _, name := range names {
		code := countries.ByName(name).Alpha2()
		if code == "" || code == "??" {
			continue
		}
		opts = append(opts, CountryOption{Name: name, Code: code})
		lookup[strings.ToLower(name)] = code
	}
	return opts, lookup
}
