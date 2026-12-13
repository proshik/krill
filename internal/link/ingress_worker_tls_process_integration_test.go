//go:build integration

package link

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcnetwork "github.com/testcontainers/testcontainers-go/network"
)

const (
	workerFrontHost = "gateway.worker.example.test"
	workerTLSListen = "8443"
)

type workerLabConnKey struct{}

func TestIngressWorkerTLSFixtureProcess(t *testing.T) {
	role := os.Getenv("KRILL_WORKER_LAB_ROLE")
	if role == "" {
		t.Skip("started only by the worker fixture")
	}
	if runtime.GOOS != "linux" {
		t.Fatal("fixture processes require Linux namespaces")
	}
	if _, err := os.Stat("/.dockerenv"); err != nil {
		t.Fatal("fixture process requires its disposable container")
	}
	port := os.Getenv("KRILL_WORKER_LAB_PORT")
	switch role {
	case "network":
		if os.Getenv("DOCKER_HOST") != "unix:///var/run/docker.sock" || os.Getenv("TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE") != "/var/run/docker.sock" {
			t.Fatal("network setup requires both nested Docker socket settings")
		}
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		if name := os.Getenv("KRILL_WORKER_LAB_NETWORK"); name != "" {
			nw, err := testcontainers.GenericNetwork(ctx, testcontainers.GenericNetworkRequest{NetworkRequest: testcontainers.NetworkRequest{
				Name: name, Driver: "overlay", Attachable: true, Labels: testcontainers.GenericLabels(),
			}})
			pathMust(t, err)
			fmt.Printf("LAB NETWORK %s %s\n", nw.(*testcontainers.DockerNetwork).ID, name)
		} else {
			nw, err := tcnetwork.New(ctx, tcnetwork.WithDriver("overlay"), tcnetwork.WithAttachable())
			pathMust(t, err)
			fmt.Printf("LAB NETWORK %s %s\n", nw.ID, nw.Name)
		}
		_, _ = io.Copy(io.Discard, os.Stdin)
	case "app":
		workerLabAppProcess(t, port)
	case "retirement-helper":
		workerLabRetirementProcess(t, port)
	case "retirement-idle":
		workerLabIdlePeer(t)
	case "product-overlay-probe":
		cfg := &tls.Config{RootCAs: workerLabRoots(t, "/gate/helper-ca.pem"), ServerName: os.Getenv("KRILL_WORKER_LAB_IDENTITY"), MinVersion: tls.VersionTLS13}
		addr := net.JoinHostPort(os.Getenv("KRILL_WORKER_LAB_OVERLAY_IP"), workerTLSListen)
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp4", addr, cfg)
		if err == nil {
			defer conn.Close()
			pathMust(t, conn.SetDeadline(time.Now().Add(3*time.Second)))
			_, err = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: gateway.worker.example.test\r\n\r\n")
			if err == nil {
				_, err = conn.Read(make([]byte, 1))
			}
		}
		if err == nil || !strings.Contains(err.Error(), "tls: certificate required") {
			t.Fatalf("expected an explicit mTLS refusal, got %v", err)
		}
		fmt.Printf("LAB OVERLAY DENIED %v\n", err)
	case "retirement-app-probe":
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, "GET", "http://127.0.0.1:"+port+"/", nil)
		pathMust(t, err)
		resp, err := http.DefaultClient.Do(req)
		pathMust(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
		pathMust(t, err)
		if resp.StatusCode != 200 {
			t.Fatalf("live loopback check returned %d", resp.StatusCode)
		}
		fmt.Printf("APP PROBE %s\n", body)
	case "helper":
		ln, err := net.Listen("tcp4", net.JoinHostPort(os.Getenv("KRILL_WORKER_LAB_OVERLAY_IP"), workerTLSListen))
		pathMust(t, err)
		var serial atomic.Int64
		proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: "127.0.0.1:" + port})
		proxy.Transport = &http.Transport{DialContext: (&net.Dialer{Timeout: 2 * time.Second}).DialContext, ResponseHeaderTimeout: 3 * time.Second}
		proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
			fmt.Printf("HELPER LOOPBACK REFUSED port=%s err=%v\n", port, err)
			http.Error(w, "fixture loopback unavailable", http.StatusBadGateway)
		}
		srv := http.Server{
			ReadHeaderTimeout: 3 * time.Second,
			TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12, SessionTicketsDisabled: true},
			ConnContext: func(ctx context.Context, _ net.Conn) context.Context {
				id := serial.Add(1)
				fmt.Printf("HELPER TLS ACCEPT conn=%d\n", id)
				return context.WithValue(ctx, workerLabConnKey{}, id)
			},
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Printf("HELPER HTTP conn=%d port=%s\n", r.Context().Value(workerLabConnKey{}), port)
				proxy.ServeHTTP(w, r)
			}),
		}
		fmt.Printf("HELPER LISTEN %s loopback=%s\n", ln.Addr(), port)
		pathMust(t, srv.ServeTLS(ln, "/keys/leaf.pem", "/keys/leaf.key"))
	case "probe":
		workerLabProbeProcess(t)
	case "sockets":
		workerLabTLSConnections(t)
	case "retired":
		workerLabTLSConnections(t)
		workerLabRetiredProcess(t, port)
	default:
		t.Fatal("unknown fixture role")
	}
}

func workerLabAppProcess(t *testing.T, port string) {
	host, err := os.Hostname()
	pathMust(t, err)
	marker := "task=" + host + " port=" + port
	ln, err := net.Listen("tcp4", "127.0.0.1:"+port)
	pathMust(t, err)
	fmt.Printf("APP READY %s\n", marker)
	var serial atomic.Int64
	var peers sync.Map
	srv := http.Server{
		ReadHeaderTimeout: 3 * time.Second,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			id := serial.Add(1)
			peers.Store(c, id)
			return context.WithValue(ctx, workerLabConnKey{}, id)
		},
		ConnState: func(c net.Conn, state http.ConnState) {
			if state == http.StateClosed {
				id, _ := peers.LoadAndDelete(c)
				fmt.Printf("APP CLOSED conn=%d\n", id)
			}
		},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Printf("APP HIT %s\n", marker)
			kind, epoch := r.URL.Query().Get("retire"), r.URL.Query().Get("epoch")
			if kind == "stream" || kind == "idle" {
				fmt.Printf("APP %s peer %s conn=%d\n", kind, epoch, r.Context().Value(workerLabConnKey{}))
			}
			if kind != "stream" {
				_, _ = io.WriteString(w, marker)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := http.NewResponseController(w)
			tick := time.NewTicker(75 * time.Millisecond)
			defer tick.Stop()
			for {
				if _, err := fmt.Fprintln(w, marker); err != nil || flusher.Flush() != nil {
					return
				}
				select {
				case <-r.Context().Done():
					return
				case <-tick.C:
				}
			}
		}),
	}
	pathMust(t, srv.Serve(ln))
}

func workerLabIdlePeer(t *testing.T) {
	cfg := &tls.Config{ServerName: os.Getenv("KRILL_WORKER_LAB_IDENTITY"), MinVersion: tls.VersionTLS12}
	if os.Getenv("KRILL_WORKER_LAB_CLIENT_CERT") == "1" {
		cfg.RootCAs = workerLabRoots(t, "/gate/helper-ca.pem")
		pair, err := tls.LoadX509KeyPair("/gate/helper-gateway.pem", "/gate/helper-gateway.key")
		pathMust(t, err)
		cfg.Certificates = []tls.Certificate{pair}
	} else {
		cfg.RootCAs = workerLabRoots(t, "/gate/ca.pem")
	}
	addr := net.JoinHostPort(os.Getenv("KRILL_WORKER_LAB_OVERLAY_IP"), workerTLSListen)
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp4", addr, cfg)
	pathMust(t, err)
	defer conn.Close()
	pathMust(t, conn.SetDeadline(time.Now().Add(25*time.Second)))
	_, err = fmt.Fprintf(conn, "GET /?retire=idle&epoch=%s HTTP/1.1\r\nHost: %s\r\n\r\n", os.Getenv("KRILL_WORKER_LAB_EPOCH"), workerFrontHost)
	pathMust(t, err)
	rd := bufio.NewReader(conn)
	resp, err := http.ReadResponse(rd, &http.Request{Method: "GET"})
	pathMust(t, err)
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	pathMust(t, err)
	pathMust(t, resp.Body.Close())
	if resp.StatusCode != 200 || resp.Close || resp.ContentLength != int64(len(body)) {
		t.Fatalf("did not establish a usable TLS keep-alive: %d close=%t", resp.StatusCode, resp.Close)
	}
	fmt.Printf("LAB IDLE LIVE %s\n", body)
	if _, err := rd.ReadByte(); !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, syscall.ECONNRESET) {
		t.Fatalf("idle TLS must observe remote EOF/reset, not a timeout: %v", err)
	} else {
		fmt.Printf("LAB IDLE CLOSED %v\n", err)
	}
}

const workerLabGrantWindow = 8 * time.Second

type workerLabRetirement struct {
	epoch, addr     string
	start           time.Time
	ctx             context.Context
	cancel          context.CancelFunc
	srv             *http.Server
	mu              sync.Mutex
	ln              net.Listener
	done            chan struct{}
	timer           *time.Timer
	pending, serial uint64
	sent, deadline  time.Time
	terminal        bool
	front, loopback map[*workerLabWire]struct{}
	work, accepted  sync.WaitGroup
	forwarded       atomic.Int64
}

type workerLabWire struct {
	net.Conn
	gate   *workerLabRetirement
	owned  map[*workerLabWire]struct{}
	stream atomic.Bool
}

func (c *workerLabWire) Read(p []byte) (int, error) {
	if !c.gate.allowed() {
		return 0, net.ErrClosed
	}
	return c.Conn.Read(p)
}

func (c *workerLabWire) Write(p []byte) (int, error) {
	if !c.gate.allowed() {
		return 0, net.ErrClosed
	}
	n, err := c.Conn.Write(p)
	if n > 0 && c.stream.Load() {
		c.gate.forwarded.Store(time.Since(c.gate.start).Microseconds())
	}
	return n, err
}

func (c *workerLabWire) Close() error {
	err := c.Conn.Close()
	c.gate.mu.Lock()
	delete(c.owned, c)
	c.gate.mu.Unlock()
	return err
}

type workerLabRetirementListener struct {
	net.Listener
	gate *workerLabRetirement
}

func (l workerLabRetirementListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	g := l.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.allowedLocked() {
		_ = conn.Close()
		return nil, net.ErrClosed
	}
	wire := &workerLabWire{Conn: conn, gate: g, owned: g.front}
	g.front[wire] = struct{}{}
	g.accepted.Add(1)
	return wire, nil
}

func (g *workerLabRetirement) allowedLocked() bool {
	return !g.terminal && g.ln != nil && time.Now().Before(g.deadline)
}

func (g *workerLabRetirement) allowed() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.allowedLocked()
}

func (g *workerLabRetirement) begin() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.allowedLocked() {
		return false
	}
	g.work.Add(1)
	return true
}

func (g *workerLabRetirement) dial(ctx context.Context, _, addr string) (net.Conn, error) {
	if !g.begin() {
		return nil, net.ErrClosed
	}
	defer g.work.Done()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	stop := context.AfterFunc(g.ctx, cancel)
	defer stop()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", addr)
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.allowedLocked() {
		_ = conn.Close()
		return nil, net.ErrClosed
	}
	wire := &workerLabWire{Conn: conn, gate: g, owned: g.loopback}
	g.loopback[wire] = struct{}{}
	return wire, nil
}

func (g *workerLabRetirement) grant(ticket string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.terminal {
		return "FIXTURE REJECT terminal"
	}
	if g.ln != nil && !g.allowedLocked() {
		return "FIXTURE REJECT expired"
	}
	deadline := g.sent.Add(workerLabGrantWindow)
	if g.pending == 0 || ticket != strconv.FormatUint(g.pending, 10) || !time.Now().Before(deadline) {
		return "FIXTURE REJECT challenge"
	}
	g.pending, g.deadline = 0, deadline
	if g.ln == nil {
		ln, err := net.Listen("tcp4", g.addr)
		if err != nil {
			return fmt.Sprintf("LAB FAIL listen: %v", err)
		}
		g.ln = ln
		go func() {
			defer close(g.done)
			if err := g.srv.ServeTLS(workerLabRetirementListener{Listener: ln, gate: g}, "/keys/leaf.pem", "/keys/leaf.key"); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
				fmt.Printf("LAB FAIL ServeTLS: %v\n", err)
			}
		}()
	}
	if g.timer != nil {
		g.timer.Stop()
	}
	g.timer = time.AfterFunc(time.Until(deadline), func() { g.retire("expiry") })
	return fmt.Sprintf("FIXTURE GRANTED epoch=%s deadline_us=%d", g.epoch, deadline.Sub(g.start).Microseconds())
}

func (g *workerLabRetirement) retire(reason string) {
	g.mu.Lock()
	now := time.Now()
	if g.terminal || g.ln == nil || (reason == "expiry" && now.Before(g.deadline)) {
		g.mu.Unlock()
		return
	}
	g.terminal = true
	g.timer.Stop()
	deadline := g.deadline.Sub(g.start).Microseconds()
	front, loopback := make([]*workerLabWire, 0, len(g.front)), make([]*workerLabWire, 0, len(g.loopback))
	for c := range g.front {
		front = append(front, c)
	}
	for c := range g.loopback {
		loopback = append(loopback, c)
	}
	g.mu.Unlock()

	_ = g.ln.Close()
	for _, c := range front {
		_ = c.Close()
	}
	frontClosed := time.Since(g.start).Microseconds()
	for _, c := range loopback {
		_ = c.Close()
	}
	loopbackClosed := time.Since(g.start).Microseconds()
	g.cancel()
	<-g.done
	g.work.Wait()
	g.accepted.Wait()
	fmt.Printf("FIXTURE ACK epoch=%s reason=%s trigger_us=%d deadline_us=%d forwarded_us=%d front_us=%d loopback_us=%d front=%d loopback=%d\n",
		g.epoch, reason, now.Sub(g.start).Microseconds(), deadline, g.forwarded.Load(), frontClosed, loopbackClosed, len(front), len(loopback))
}

func workerLabRetirementProcess(t *testing.T, port string) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	g := &workerLabRetirement{epoch: os.Getenv("KRILL_WORKER_LAB_EPOCH"), start: time.Now(), ctx: ctx, cancel: cancel,
		addr: net.JoinHostPort(os.Getenv("KRILL_WORKER_LAB_OVERLAY_IP"), workerTLSListen), done: make(chan struct{}),
		front: make(map[*workerLabWire]struct{}), loopback: make(map[*workerLabWire]struct{})}
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: "127.0.0.1:" + port})
	proxy.Transport = &http.Transport{DialContext: g.dial, ResponseHeaderTimeout: 3 * time.Second}
	g.srv = &http.Server{
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 3 * time.Second,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12, SessionTicketsDisabled: true},
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, workerLabConnKey{}, c.(*tls.Conn).NetConn().(*workerLabWire))
		},
		ConnState: func(_ net.Conn, state http.ConnState) {
			if state == http.StateClosed {
				g.accepted.Done()
			}
		},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !g.begin() {
				panic(http.ErrAbortHandler)
			}
			defer g.work.Done()
			if r.URL.Query().Get("retire") == "stream" {
				r.Context().Value(workerLabConnKey{}).(*workerLabWire).stream.Store(true)
			}
			proxy.ServeHTTP(w, r)
		}),
	}
	s := bufio.NewScanner(os.Stdin)
	for s.Scan() {
		f := strings.Fields(s.Text())
		switch {
		case len(f) == 1 && f[0] == "status":
			g.mu.Lock()
			state := "denied"
			if g.allowedLocked() {
				state = "allowed"
			}
			fmt.Printf("FIXTURE STATUS %s %s\n", g.epoch, state)
			g.mu.Unlock()
		case len(f) == 1 && f[0] == "challenge":
			g.mu.Lock()
			g.serial++
			g.pending, g.sent = g.serial, time.Now()
			fmt.Printf("FIXTURE CHALLENGE %d\n", g.pending)
			g.mu.Unlock()
		case len(f) < 2 || f[1] != g.epoch:
			fmt.Println("FIXTURE REJECT wrong-epoch")
		case len(f) == 3 && f[0] == "grant":
			fmt.Println(g.grant(f[2]))
		case len(f) == 2 && f[0] == "revoke":
			g.retire("revoke")
		default:
			t.Fatalf("unexpected fixture control command %q", f)
		}
	}
	pathMust(t, s.Err())
}

func workerLabTLSConnections(t *testing.T) {
	t.Helper()
	p, err := strconv.Atoi(workerTLSListen)
	pathMust(t, err)
	port := fmt.Sprintf(":%04X", p)
	raw, err := os.ReadFile("/proc/net/tcp")
	pathMust(t, err)
	var established, listen int
	for _, row := range strings.Split(string(raw), "\n") {
		cols := strings.Fields(row)
		if len(cols) >= 4 && strings.HasSuffix(cols[1], port) {
			switch cols[3] {
			case "01":
				established++
			case "0A":
				listen++
			}
		}
	}
	fmt.Printf("LAB HELPER SOCKETS listen=%d established=%d local-port=%s\n", listen, established, workerTLSListen)
}

func workerLabRetiredProcess(t *testing.T, port string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp4", "127.0.0.1:"+port, time.Second)
	if err == nil {
		_ = conn.Close()
		t.Fatal("retired helper's old application port is still listening")
	}
	fmt.Printf("LAB RETIRED app loopback refused: %v\n", err)
	pem, err := os.ReadFile("/keys/ca.pem")
	pathMust(t, err)
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		t.Fatal("missing fixture root")
	}
	tr := &http.Transport{
		DisableKeepAlives: true,
		TLSClientConfig:   &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12, ServerName: os.Getenv("KRILL_WORKER_LAB_IDENTITY")},
	}
	c := &http.Client{Transport: tr, Timeout: 2 * time.Second}
	addr := net.JoinHostPort(os.Getenv("KRILL_WORKER_LAB_OVERLAY_IP"), workerTLSListen)
	resp, err := c.Get("https://" + addr + "/")
	if err != nil {
		fmt.Printf("LAB RETIRED local helper TLS listener unreachable: %v\n", err)
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	pathMust(t, err)
	if resp.StatusCode != http.StatusBadGateway || string(body) != "fixture loopback unavailable\n" {
		t.Fatalf("old TLS listener served a retired binding: %d %q", resp.StatusCode, body)
	}
	fmt.Println("LAB RETIRED local helper still authenticates old identity, but replies 502 because the old loopback app is gone")
}

func workerLabRoots(t *testing.T, file string) *x509.CertPool {
	t.Helper()
	pem, err := os.ReadFile(file)
	pathMust(t, err)
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		t.Fatal("missing fixture root")
	}
	return roots
}

func workerLabProbeProcess(t *testing.T) {
	roots := workerLabRoots(t, "/gate/ca.pem")
	protocols := new(http.Protocols)
	protocols.SetHTTP2(true)
	tr := &http.Transport{
		Protocols: protocols, TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, "127.0.0.1:443")
		},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	cc, err := tr.NewClientConn(ctx, "https", workerFrontHost+":443")
	cancel()
	pathMust(t, err)
	defer cc.Close()
	fmt.Println("LAB PROBE READY")
	s := bufio.NewScanner(os.Stdin)
	for s.Scan() {
		route := s.Text()
		if stream, ok := strings.CutPrefix(route, "stream "); ok {
			go workerLabProbeStream(t.Context(), cc, stream)
			continue
		}
		if route == "state" {
			if err := cc.Err(); err != nil {
				fmt.Printf("LAB STATE closed %v\n", err)
			} else {
				fmt.Printf("LAB STATE open terminal-error=none in-flight=%d\n", cc.InFlight())
			}
			continue
		}
		workerLabProbeRequest(t, cc, route)
	}
	pathMust(t, s.Err())
}

func workerLabProbeStream(ctx context.Context, cc *http.ClientConn, route string) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", "https://"+workerFrontHost+route, nil)
	if err != nil {
		fmt.Printf("LAB FAIL streaming request: %v\n", err)
		return
	}
	resp, err := cc.RoundTrip(req)
	if err != nil {
		fmt.Printf("LAB FAIL opening stream: %v\n", err)
		return
	}
	defer resp.Body.Close()
	if resp.TLS == nil || resp.TLS.NegotiatedProtocol != "h2" || resp.ProtoMajor != 2 || resp.StatusCode != 200 {
		fmt.Printf("LAB FAIL expected HTTP/2 stream with 200, got %s %d\n", resp.Proto, resp.StatusCode)
		return
	}
	s := bufio.NewScanner(resp.Body)
	var chunks int
	for s.Scan() {
		chunks++
		if chunks == 2 {
			fmt.Printf("LAB STREAM START %s\n", s.Text())
		}
	}
	err = s.Err()
	if chunks < 2 || ctx.Err() != nil || (err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !strings.Contains(err.Error(), "stream error:")) {
		fmt.Printf("LAB FAIL stream did not end by EOF/reset: chunks=%d err=%v context=%v\n", chunks, err, ctx.Err())
		return
	}
	fmt.Printf("LAB STREAM END chunks=%d err=%v\n", chunks, err)
}

func workerLabProbeRequest(t *testing.T, cc *http.ClientConn, route string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, "GET", "https://"+workerFrontHost+route, nil)
	pathMust(t, err)
	resp, err := cc.RoundTrip(request)
	pathMust(t, err)
	defer resp.Body.Close()
	if resp.TLS == nil || resp.TLS.NegotiatedProtocol != "h2" || resp.ProtoMajor != 2 {
		t.Fatal("fixture frontend did not negotiate h2")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	pathMust(t, err)
	fmt.Printf("LAB HTTP %d %q\n", resp.StatusCode, body)
}
