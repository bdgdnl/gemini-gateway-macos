package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const googleAPI = "https://daily-cloudcode-pa.googleapis.com"
const maxRequestBody = 64 << 20

var addressPattern = regexp.MustCompile(`^http://127\.0\.0\.1:([0-9]{4,5})/([a-f0-9]{10})$`)
var operationPattern = regexp.MustCompile(`^[a-zA-Z0-9_]{1,80}$`)
var pathName = regexp.MustCompile(`^(v[0-9]+(internal|beta[0-9]*)?|[a-zA-Z_-]{1,40})$`)
var connectHost = regexp.MustCompile(`^[a-zA-Z0-9-]+(\.[a-zA-Z0-9-]+)+$`)

type activeRoute struct {
	route
	patch     bool
	transport *http.Transport
	ctx       context.Context
	cancel    context.CancelFunc
}

type gateway struct {
	endpoint string
	proxy    string
	token    string
	server   *http.Server
	upstream *url.URL
	log      func(string)
	slots    chan struct{}

	mu     sync.Mutex
	active *activeRoute
	events []string
}

func startGateway(endpoint, upstream string, r route, patch bool, log func(string)) (*gateway, error) {
	port := "0"
	token := ""
	if endpoint != "" {
		match := addressPattern.FindStringSubmatch(endpoint)
		if match == nil {
			return nil, errors.New("Некорректный сохранённый адрес шлюза.")
		}
		n, _ := strconv.Atoi(match[1])
		if n < 1024 || n > 65535 {
			return nil, errors.New("Недопустимый порт шлюза.")
		}
		port, token = match[1], match[2]
	} else {
		var secret [5]byte
		if _, err := rand.Read(secret[:]); err != nil {
			return nil, err
		}
		token = hex.EncodeToString(secret[:])
	}
	base, err := url.Parse(upstream)
	if err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:"+port)
	if err != nil {
		return nil, fmt.Errorf("Не удалось открыть локальный порт %s. Проверьте, не запущена ли другая копия Gateway.", port)
	}
	g := &gateway{
		proxy: "http://" + listener.Addr().String(), token: token,
		upstream: base, log: log, slots: make(chan struct{}, 32),
	}
	g.endpoint = g.proxy + "/" + token
	g.apply(r, patch)
	g.server = &http.Server{
		Handler: g, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
		IdleTimeout: 15 * time.Second, MaxHeaderBytes: 64 << 10,
	}
	go g.server.Serve(gatewayListener{listener})
	return g, nil
}

// net/http strips Content-Length when Transfer-Encoding is present. Validate
// framing while the original headers are available, before net/http parses
// them. Gateway closes the downstream connection after the first request.
type gatewayListener struct{ net.Listener }

func (l gatewayListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &gatewayConn{Conn: conn}, nil
}

type gatewayConn struct {
	net.Conn
	reader io.Reader
}

func (c *gatewayConn) Read(p []byte) (int, error) {
	if c.reader == nil {
		raw := bufio.NewReaderSize(c.Conn, 16<<10)
		var headers bytes.Buffer
		lengths, transfers := 0, 0
		for {
			line, err := raw.ReadSlice('\n')
			if err != nil {
				if !errors.Is(err, bufio.ErrBufferFull) {
					return 0, err
				}
				break
			}
			if !bytes.HasSuffix(line, []byte("\r\n")) || headers.Len()+len(line) > 64<<10 {
				break
			}
			if headers.Len() != 0 {
				if len(line) == 2 {
					headers.Write(line)
					c.reader = io.MultiReader(bytes.NewReader(headers.Bytes()), raw)
					return c.reader.Read(p)
				}
				key, _, ok := bytes.Cut(line, []byte(":"))
				if !ok || len(key) == 0 || line[0] == ' ' || line[0] == '\t' {
					break
				}
				if bytes.EqualFold(key, []byte("Content-Length")) {
					lengths++
				}
				if bytes.EqualFold(key, []byte("Transfer-Encoding")) {
					transfers++
				}
				if lengths > 1 || transfers > 1 || lengths != 0 && transfers != 0 {
					break
				}
			}
			headers.Write(line)
		}
		c.reader = strings.NewReader("invalid request\r\n\r\n")
	}
	return c.reader.Read(p)
}

func (g *gateway) apply(r route, patch bool) {
	ctx, cancel := context.WithCancel(context.Background())
	next := &activeRoute{route: r, patch: patch, transport: r.transport(), ctx: ctx, cancel: cancel}
	g.mu.Lock()
	old := g.active
	g.active = next
	g.mu.Unlock()
	if old != nil {
		old.cancel()
		old.transport.CloseIdleConnections()
	}
	g.log("Маршрут активен. " + r.label())
}

func (g *gateway) current() *activeRoute {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active
}

func (g *gateway) stop() {
	active := g.current()
	active.cancel()
	active.transport.CloseIdleConnections()
	g.server.Close()
}

func (g *gateway) record(event string) {
	g.mu.Lock()
	if len(g.events) == 40 {
		copy(g.events, g.events[1:])
		g.events = g.events[:39]
	}
	g.events = append(g.events, event)
	g.mu.Unlock()
	g.log(event)
}

func jsonReply(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(value)
}

func reject(w http.ResponseWriter, status int, reason string) {
	jsonReply(w, status, map[string]string{"message": reason})
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	// Treat each local request independently, including streams and route changes.
	w.Header().Set("Connection", "close")
	if _, origin := req.Header["Origin"]; origin || strings.EqualFold(req.Header.Get("Sec-Fetch-Site"), "cross-site") {
		reject(w, 403, "Browser requests are not allowed")
		return
	}
	select {
	case g.slots <- struct{}{}:
		defer func() { <-g.slots }()
	default:
		reject(w, 503, "Gateway is busy")
		return
	}
	active := g.current()
	if req.Method == "CONNECT" {
		g.tunnel(w, req, active)
		return
	}
	host := strings.TrimPrefix(g.proxy, "http://")
	if !strings.EqualFold(req.Host, host) && !strings.EqualFold(req.Host, "localhost"+strings.TrimPrefix(host, "127.0.0.1")) {
		reject(w, 403, "Invalid Host")
		return
	}
	prefix, path, ok := strings.Cut(strings.TrimPrefix(req.RequestURI, "/"), "/")
	if !ok || !strings.HasPrefix(req.RequestURI, "/") || subtle.ConstantTimeCompare([]byte(prefix), []byte(g.token)) != 1 {
		reject(w, 404, "Not found")
		return
	}
	path = "/" + path
	if !safeAPITarget(path) {
		reject(w, 404, "Invalid API path")
		return
	}
	if req.Method == "GET" {
		switch path {
		case "/health":
			reject(w, 200, "ready")
			return
		case "/diagnostics":
			g.mu.Lock()
			events := append([]string{}, g.events...)
			g.mu.Unlock()
			jsonReply(w, 200, map[string][]string{"events": events})
			return
		}
	}
	switch req.Method {
	case "GET", "POST", "HEAD", "PUT", "PATCH", "DELETE", "OPTIONS":
	default:
		reject(w, 405, "Unsupported HTTP method")
		return
	}
	g.relay(w, req, active, path)
}

func safeAPITarget(target string) bool {
	rawPath, _, _ := strings.Cut(target, "?")
	if strings.HasPrefix(rawPath, "//") || strings.Contains(target, "#") ||
		strings.ContainsFunc(target, func(r rune) bool { return r <= 32 || r == 127 }) {
		return false
	}
	path, err := url.PathUnescape(rawPath)
	if err != nil || strings.Contains(path, "\\") || strings.Contains(path, "://") ||
		strings.HasPrefix(path, "//") || strings.ContainsFunc(path, func(r rune) bool { return r < 32 || r == 127 }) {
		return false
	}
	for _, part := range strings.Split(path, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

func operationLabel(target string) string {
	path, _, _ := strings.Cut(target, "?")
	if op, ok := strings.CutPrefix(path, "/v1internal:"); ok && operationPattern.MatchString(op) {
		return op
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	limit := min(len(parts), 2)
	hideSecond := false
	for i, part := range parts[:limit] {
		if !pathName.MatchString(part) || (i == 1 && hideSecond) {
			parts[i] = "<id>"
		}
		switch part {
		case "projects", "users", "accounts", "conversations", "trajectories", "instances", "sessions":
			hideSecond = true
		}
	}
	extra := ""
	if len(parts) > limit {
		extra = "/…"
	}
	return "/" + strings.Join(parts[:limit], "/") + extra
}

func withoutHopHeaders(header http.Header) http.Header {
	out := header.Clone()
	for _, line := range header.Values("Connection") {
		for _, name := range strings.Split(line, ",") {
			out.Del(strings.TrimSpace(name))
		}
	}
	for _, name := range []string{"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
		"Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade"} {
		out.Del(name)
	}
	return out
}

func (g *gateway) relay(w http.ResponseWriter, req *http.Request, active *activeRoute, path string) {
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, maxRequestBody))
	if err != nil || (req.Method == "HEAD" && len(body) != 0) {
		reject(w, 400, "Invalid or incomplete request")
		return
	}
	if active.iface != "" {
		if _, err := vpnControl(active.iface); err != nil {
			g.record(err.Error())
			reject(w, 503, "VPN tunnel is unavailable")
			return
		}
	}
	ctx, cancel := context.WithTimeout(req.Context(), 10*time.Minute)
	defer cancel()
	stop := context.AfterFunc(active.ctx, cancel)
	defer stop()

	out, err := http.NewRequestWithContext(ctx, req.Method, g.upstream.String()+path, bytes.NewReader(body))
	if err != nil {
		reject(w, 400, "Invalid API path")
		return
	}
	out.ContentLength = int64(len(body))
	if len(body) == 0 {
		out.Body = http.NoBody
	}
	out.Header = withoutHopHeaders(req.Header)
	out.Header.Del("Content-Length")
	out.Header.Del("Expect")
	out.Header.Set("Accept-Encoding", "identity")
	if !strings.HasPrefix(g.upstream.String(), "http://127.0.0.1:") && out.URL.Scheme != "https" {
		reject(w, 502, "HTTPS required")
		return
	}
	res, err := active.transport.RoundTrip(out)
	op := operationLabel(path)
	if err != nil {
		g.record(op + ": нет ответа Google. Проверьте маршрут " + active.label() + ".")
		reject(w, 502, "Upstream connection failed; check selected connection")
		return
	}
	defer res.Body.Close()
	g.record(fmt.Sprintf("%s: Google HTTP %d (%s).", op, res.StatusCode, req.Method))

	header := withoutHopHeaders(res.Header)
	header.Set("Cache-Control", "no-store")
	var output io.Reader = res.Body
	rawPath, _, _ := strings.Cut(path, "?")
	if active.patch && req.Method != "HEAD" && rawPath == "/v1internal:loadCodeAssist" &&
		res.StatusCode >= 200 && res.StatusCode < 300 {
		const maxEligibility = 8 << 20
		encoding := header.Get("Content-Encoding")
		if encoding != "" && !strings.EqualFold(encoding, "identity") {
			reject(w, 502, "Unexpected response encoding")
			return
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, maxEligibility+1))
		if err != nil || len(data) > maxEligibility {
			reject(w, 502, "Upstream response failed")
			return
		}
		if updated, changed := patchEligibility(data); changed {
			data = updated
			header.Del("Content-Encoding")
			header.Del("ETag")
			header.Del("Content-MD5")
		}
		header.Set("Content-Length", strconv.Itoa(len(data)))
		output = bytes.NewReader(data)
	}
	for name, values := range header {
		w.Header()[name] = values
	}
	w.WriteHeader(res.StatusCode)
	if req.Method == "HEAD" {
		return
	}
	flusher := http.NewResponseController(w)
	flusher.Flush()
	sample := &errorSample{}
	if res.StatusCode >= 400 {
		output = io.TeeReader(output, sample)
	}
	if _, err := io.Copy(flushResponse{w, flusher}, output); err != nil && ctx.Err() == nil {
		g.log("Ответ Google прерван.")
	}
	if summary := serviceErrorSummary(sample.data); summary != "" {
		g.record(summary)
	}
}

type flushResponse struct {
	io.Writer
	controller *http.ResponseController
}

func (w flushResponse) Write(p []byte) (int, error) {
	w.controller.SetWriteDeadline(time.Now().Add(30 * time.Second))
	n, err := w.Writer.Write(p)
	if err == nil {
		err = w.controller.Flush()
	}
	return n, err
}

type errorSample struct{ data []byte }

func (s *errorSample) Write(p []byte) (int, error) {
	s.data = append(s.data, p[:min(len(p), (64<<10)-len(s.data))]...)
	return len(p), nil
}

func (g *gateway) tunnel(w http.ResponseWriter, req *http.Request, active *activeRoute) {
	host, port, err := net.SplitHostPort(req.RequestURI)
	lower := strings.ToLower(host)
	if err != nil || port != "443" || len(host) > 253 || !connectHost.MatchString(host) ||
		net.ParseIP(host) != nil || strings.HasSuffix(lower, ".local") || strings.HasSuffix(lower, ".localhost") ||
		!strings.ContainsAny(lower, "abcdefghijklmnopqrstuvwxyz") {
		reject(w, 403, "Only public HTTPS hostnames are allowed")
		return
	}
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	stopCancel := context.AfterFunc(active.ctx, cancel)
	defer stopCancel()
	remote, err := active.dial(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		reject(w, 503, "Selected connection is unavailable")
		g.record("CONNECT: выбранный маршрут недоступен.")
		return
	}
	defer remote.Close()
	client, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer client.Close()
	deadline := time.Now().Add(10 * time.Minute)
	client.SetDeadline(deadline)
	remote.SetDeadline(deadline)
	stopClose := context.AfterFunc(ctx, func() { client.Close(); remote.Close() })
	defer stopClose()
	if _, err := buffered.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	if err := buffered.Flush(); err != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		io.Copy(remote, buffered.Reader)
		if writer, ok := remote.(interface{ CloseWrite() error }); ok {
			writer.CloseWrite()
		}
	}()
	io.Copy(client, remote)
	client.Close()
	remote.Close()
	<-done
}

func patchEligibility(data []byte) ([]byte, bool) {
	var object map[string]any
	if json.Unmarshal(data, &object) != nil || object == nil {
		return data, false
	}
	if _, hasError := object["error"]; hasError {
		return data, false
	}
	var tier map[string]any
	for _, key := range []string{"ineligibleTiers", "ineligible_tiers", "inexigibleTiers", "inexigible_tiers"} {
		if entries, ok := object[key].([]any); tier == nil && ok && len(entries) > 0 {
			if entry, ok := entries[0].(map[string]any); ok {
				tier, _ = entry["tier"].(map[string]any)
			}
		}
		delete(object, key)
	}
	if object["currentTier"] == nil {
		if tier == nil {
			tier = map[string]any{"id": "free-tier", "name": "FREE_TIER", "description": "Antigravity Free Tier", "isDefault": true}
		}
		object["currentTier"] = tier
	}
	if allowed, _ := object["allowedTiers"].([]any); len(allowed) == 0 {
		object["allowedTiers"] = []any{object["currentTier"]}
	}
	out, err := json.Marshal(object)
	return out, err == nil
}

func serviceErrorSummary(data []byte) string {
	var result struct {
		Error *struct{ Message, Status string }
	}
	if json.Unmarshal(data, &result) != nil || result.Error == nil {
		return ""
	}
	message := strings.ToLower(result.Error.Message)
	for _, rule := range []struct {
		phrases []string
		summary string
	}{
		{[]string{"location", "region", "country"}, "Google отклонил регион. Выберите другой сервер подключения в Happ."},
		{[]string{"quota", "rate limit"}, "Google сообщил об ограничении квоты или частоты запросов."},
		{[]string{"project"}, "Google отклонил конфигурацию проекта аккаунта."},
		{[]string{"invalid json", "unknown name", "invalid value"}, "Формат запроса не соответствует API Google."},
		{[]string{"token", "unauthenticated"}, "Google не принял авторизацию. Требуется повторный вход."},
		{[]string{"permission"}, "Google отказал аккаунту в доступе."},
	} {
		for _, phrase := range rule.phrases {
			if strings.Contains(message, phrase) {
				return rule.summary
			}
		}
	}
	switch result.Error.Status {
	case "INVALID_ARGUMENT", "PERMISSION_DENIED", "UNAUTHENTICATED", "RESOURCE_EXHAUSTED", "NOT_FOUND", "UNAVAILABLE":
		return "Google: " + result.Error.Status + "."
	}
	return "Google вернул ошибку без распознанной категории."
}
