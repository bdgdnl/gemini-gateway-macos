package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type route struct {
	value string
	proxy *url.URL
	iface string
}

func parseRoute(value string) (route, error) {
	if value == "direct" {
		return route{value: value}, nil
	}
	if name, ok := strings.CutPrefix(value, "amneziawg:"); ok && strings.TrimSpace(name) != "" {
		return route{value: value, iface: name}, nil
	}
	u, err := url.Parse(value)
	if err == nil && (u.Scheme == "http" || u.Scheme == "socks5" || u.Scheme == "socks5h") &&
		u.Hostname() != "" && u.User == nil && (u.Path == "" || u.Path == "/") &&
		u.RawQuery == "" && !u.ForceQuery && !strings.Contains(value, "#") {
		if port, err := strconv.Atoi(u.Port()); err == nil && port > 0 && port <= 65535 {
			return route{value: u.String(), proxy: u}, nil
		}
	}
	return route{}, errors.New("Укажите прокси HTTP или SOCKS5 с портом, без логина и пароля.")
}

func (r route) label() string {
	if r.iface != "" {
		return "AmneziaWG (" + r.iface + ")"
	}
	if r.proxy != nil {
		return r.value
	}
	return "Системный VPN"
}

func (r route) dial(ctx context.Context, network, address string) (net.Conn, error) {
	dialer := net.Dialer{Timeout: 7 * time.Second, KeepAlive: 30 * time.Second}
	if r.iface != "" {
		control, err := vpnControl(r.iface)
		if err != nil {
			return nil, err
		}
		dialer.Control = control
	}
	if r.proxy == nil {
		return dialer.DialContext(ctx, network, address)
	}

	conn, err := dialer.DialContext(ctx, "tcp", r.proxy.Host)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	conn.SetDeadline(time.Now().Add(7 * time.Second))
	reader := bufio.NewReader(conn)
	if r.proxy.Scheme == "http" {
		err = httpConnect(conn, reader, address)
	} else {
		err = socksConnect(conn, address)
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	conn.SetDeadline(time.Time{})
	if reader.Buffered() > 0 {
		return &bufferedTunnel{TCPConn: conn.(*net.TCPConn), reader: reader}, nil
	}
	return conn, nil
}

type bufferedTunnel struct {
	*net.TCPConn
	reader *bufio.Reader
}

func (c *bufferedTunnel) Read(p []byte) (int, error) { return c.reader.Read(p) }

func httpConnect(conn net.Conn, reader *bufio.Reader, address string) error {
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", address, address); err != nil {
		return err
	}
	// A temporary limit bounds the proxy response headers. The original buffered
	// reader retains any bytes that arrived after the CONNECT response.
	status, err := reader.ReadSlice('\n')
	if err != nil {
		return err
	}
	fields := strings.Fields(string(status))
	if len(fields) < 2 || !strings.HasPrefix(fields[0], "HTTP/1.") || fields[1] != "200" {
		return errors.New("HTTP-прокси отказал в CONNECT.")
	}
	for remaining := 64 << 10; remaining > 0; {
		line, err := reader.ReadSlice('\n')
		if err != nil {
			return err
		}
		if string(line) == "\r\n" {
			return nil
		}
		remaining -= len(line)
	}
	return errors.New("Слишком большие заголовки прокси.")
}

func socksConnect(conn net.Conn, address string) error {
	if err := socksGreeting(conn); err != nil {
		return err
	}
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil || len(host) > 255 {
		return errors.New("Неверный адрес назначения SOCKS5.")
	}
	packet := []byte{5, 1, 0}
	ip := net.ParseIP(host)
	switch {
	case ip.To4() != nil:
		packet = append(append(packet, 1), ip.To4()...)
	case ip != nil:
		packet = append(append(packet, 4), ip.To16()...)
	default:
		packet = append(append(packet, 3, byte(len(host))), host...)
	}
	if _, err := conn.Write(append(packet, byte(port>>8), byte(port))); err != nil {
		return err
	}
	var reply [4]byte
	if _, err := io.ReadFull(conn, reply[:]); err != nil || reply[0] != 5 || reply[1] != 0 {
		return errors.New("SOCKS5 отказал в соединении.")
	}
	var length int64
	switch reply[3] {
	case 1:
		length = 4
	case 4:
		length = 16
	case 3:
		if _, err := io.ReadFull(conn, reply[:1]); err != nil {
			return err
		}
		length = int64(reply[0])
	default:
		return errors.New("Неверный ответ SOCKS5.")
	}
	_, err = io.CopyN(io.Discard, conn, length+2)
	return err
}

func socksGreeting(conn net.Conn) error {
	if _, err := conn.Write([]byte{5, 1, 0}); err != nil {
		return err
	}
	var reply [2]byte
	if _, err := io.ReadFull(conn, reply[:]); err != nil || reply != [2]byte{5, 0} {
		return errors.New("SOCKS5 недоступен или требует авторизацию.")
	}
	return nil
}

func detectHapp(ctx context.Context) (string, error) {
	for _, value := range []string{
		"socks5://127.0.0.1:10808", "http://127.0.0.1:10809",
		"socks5://127.0.0.1:2080", "http://127.0.0.1:7890",
		"socks5://127.0.0.1:1080", "http://127.0.0.1:2081",
	} {
		r, _ := parseRoute(value)
		attempt, cancel := context.WithTimeout(ctx, time.Second)
		var conn net.Conn
		var err error
		if r.proxy.Scheme == "http" {
			conn, err = r.dial(attempt, "tcp", "www.google.com:443")
		} else {
			conn, err = (&net.Dialer{}).DialContext(attempt, "tcp", r.proxy.Host)
			if err == nil {
				conn.SetDeadline(time.Now().Add(time.Second))
				err = socksGreeting(conn)
			}
		}
		if conn != nil {
			conn.Close()
		}
		cancel()
		if err == nil {
			return value, nil
		}
	}
	return "", errors.New("Локальный прокси не найден. Включите Happ или укажите адрес вручную.")
}

func (r route) transport() *http.Transport {
	return &http.Transport{
		DialContext: r.dial, ForceAttemptHTTP2: true, DisableCompression: true,
		TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: time.Minute,
		IdleConnTimeout: 60 * time.Second,
		// Check the selected adapter on every request and avoid reusing a TCP
		// connection from an earlier activation of an AmneziaWG tunnel.
		DisableKeepAlives: r.iface != "",
	}
}

func (r route) probe(ctx context.Context) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", googleAPI+"/v1internal:loadCodeAssist", nil)
	tr := r.transport()
	defer tr.CloseIdleConnections()
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return 0, fmt.Errorf("Google недоступен через %s. Проверьте подключение и DNS.", r.label())
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}
