package test

import (
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cronet "github.com/sagernet/cronet-go"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"

	"github.com/stretchr/testify/require"
)

type preambleConnIDKey struct{}

type recordedRequest struct {
	ConnID     int64
	Method     string
	Path       string
	Host       string
	Headers    http.Header
	ReceivedAt time.Time
}

type preambleTestServer struct {
	addr         string
	port         uint16
	caPEM        []byte
	server       *http.Server
	listener     net.Listener
	nextConnID   atomic.Int64
	mu           sync.Mutex
	requests     []recordedRequest
	rootDelay    time.Duration
	rootBlock    chan struct{}
	rootEntered  chan struct{}
	rootEntered1 sync.Once
	rootHang     bool
	clientAuth   tls.ClientAuthType
}

func startPreambleH2Server(t *testing.T, configure func(*preambleTestServer)) *preambleTestServer {
	t.Helper()

	caPath, certPath, keyPath := generateCertificate(t, "example.org")
	caPEM, err := os.ReadFile(caPath)
	require.NoError(t, err)
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	require.NoError(t, err)

	s := &preambleTestServer{
		caPEM:       caPEM,
		rootEntered: make(chan struct{}),
	}
	if configure != nil {
		configure(s)
	}

	rawListener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	tlsListener := tls.NewListener(rawListener, &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"h2"},
		ClientAuth:   s.clientAuth,
	})
	s.listener = tlsListener
	s.addr = rawListener.Addr().String()
	s.port = uint16(rawListener.Addr().(*net.TCPAddr).Port)

	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connID, _ := r.Context().Value(preambleConnIDKey{}).(int64)
		rec := recordedRequest{
			ConnID:     connID,
			Method:     r.Method,
			Path:       r.URL.RequestURI(),
			Host:       r.Host,
			Headers:    r.Header.Clone(),
			ReceivedAt: time.Now(),
		}
		s.mu.Lock()
		s.requests = append(s.requests, rec)
		s.mu.Unlock()

		if r.Method == http.MethodConnect {
			if r.Header.Get("Proxy-Authorization") != "Basic dGVzdDp0ZXN0" {
				w.WriteHeader(http.StatusProxyAuthRequired)
				return
			}
			w.Header().Set("Padding", strings.Repeat("~", 32))
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			buf := make([]byte, 32*1024)
			for {
				n, readErr := r.Body.Read(buf)
				if n > 0 {
					if _, writeErr := w.Write(buf[:n]); writeErr != nil {
						return
					}
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
				}
				if readErr != nil {
					return
				}
			}
		}

		if r.URL.Path == "/" {
			s.rootEntered1.Do(func() { close(s.rootEntered) })
			if s.rootHang {
				<-r.Context().Done()
				return
			}
			if s.rootBlock != nil {
				select {
				case <-s.rootBlock:
				case <-r.Context().Done():
					return
				}
			}
			if s.rootDelay > 0 {
				select {
				case <-time.After(s.rootDelay):
				case <-r.Context().Done():
					return
				}
			}
			html := `<!doctype html><html><head>` +
				`<link rel="stylesheet" href="/style.css">` +
				`<script src="/app.js"></script>` +
				`<script src="https://other.example/external.js"></script>` +
				`</head><body><img src="/logo.png"></body></html>`
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
			gz := gzip.NewWriter(w)
			_, _ = gz.Write([]byte(html))
			_ = gz.Close()
			return
		}

		switch r.URL.Path {
		case "/style.css":
			w.Header().Set("Content-Type", "text/css")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("body { color: #000; }"))
		case "/app.js":
			w.Header().Set("Content-Type", "application/javascript")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("console.log('ok');"))
		case "/logo.png":
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Length", "128")
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	s.server = &http.Server{
		Handler: mux,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, preambleConnIDKey{}, s.nextConnID.Add(1))
		},
	}
	go func() {
		_ = s.server.Serve(tlsListener)
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.server.Shutdown(ctx)
		_ = s.server.Close()
	})
	return s
}

func (s *preambleTestServer) snapshot() []recordedRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]recordedRequest, len(s.requests))
	copy(out, s.requests)
	return out
}

func (s *preambleTestServer) newClient(t *testing.T, opts cronet.NaiveClientOptions) *cronet.NaiveClient {
	t.Helper()
	opts.ServerAddress = M.ParseSocksaddrHostPort("127.0.0.1", s.port)
	opts.ServerName = "example.org"
	opts.Username = "test"
	opts.Password = "test"
	opts.TrustedRootCertificates = string(s.caPEM)
	opts.DNSResolver = localhostDNSResolver(t)
	client, err := cronet.NewNaiveClient(opts)
	require.NoError(t, err)
	require.NoError(t, client.Start())
	t.Cleanup(func() { client.Close() })
	return client
}

func roundTripConn(t *testing.T, conn net.Conn, payload []byte) {
	t.Helper()
	_, err := conn.Write(payload)
	require.NoError(t, err)
	buf := make([]byte, len(payload))
	_, err = io.ReadFull(conn, buf)
	require.NoError(t, err)
	require.Equal(t, payload, buf)
}

func TestNaivePreambleH2DiscoveryAndReuse(t *testing.T) {
	srv := startPreambleH2Server(t, nil)
	client := srv.newClient(t, cronet.NaiveClientOptions{})

	conn1, err := client.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", 80))
	require.NoError(t, err)
	roundTripConn(t, conn1, []byte("first tunnel"))
	require.NoError(t, conn1.Close())

	require.Eventually(t, func() bool {
		reqs := srv.snapshot()
		seen := map[string]bool{}
		for _, r := range reqs {
			seen[r.Method+" "+r.Path] = true
		}
		return seen["GET /"] && seen["GET /style.css"] && seen["GET /app.js"] && seen["HEAD /logo.png"]
	}, 3*time.Second, 20*time.Millisecond)

	reqs := srv.snapshot()
	require.GreaterOrEqual(t, len(reqs), 5)

	require.Equal(t, http.MethodGet, reqs[0].Method)
	require.Equal(t, "/", reqs[0].Path)
	require.NotEmpty(t, reqs[0].Headers.Get("User-Agent"))
	require.NotEmpty(t, reqs[0].Headers.Get("Sec-Ch-Ua"))
	require.NotEmpty(t, reqs[0].Headers.Get("Sec-Ch-Ua-Platform"))
	require.Equal(t, "navigate", reqs[0].Headers.Get("Sec-Fetch-Mode"))
	require.Contains(t, reqs[0].Headers.Get("Accept-Encoding"), "gzip")
	require.Empty(t, reqs[0].Headers.Get("Proxy-Authorization"))
	require.Empty(t, reqs[0].Headers.Get("Padding"))

	connID := reqs[0].ConnID
	connectIdx := -1
	for i, r := range reqs {
		require.Equal(t, connID, r.ConnID, "request %d (%s %s) used different H2 session", i, r.Method, r.Path)
		require.NotContains(t, r.Path, "external.js")
		if r.Method == http.MethodConnect {
			connectIdx = i
			require.NotEmpty(t, r.Headers.Get("Padding"))
			require.Equal(t, "Basic dGVzdDp0ZXN0", r.Headers.Get("Proxy-Authorization"))
		}
	}
	require.Greater(t, connectIdx, 0, "CONNECT must follow GET /")

	beforeSecond := len(srv.snapshot())
	conn2, err := client.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", 80))
	require.NoError(t, err)
	roundTripConn(t, conn2, []byte("second tunnel"))
	require.NoError(t, conn2.Close())

	require.Eventually(t, func() bool {
		reqs2 := srv.snapshot()[beforeSecond:]
		hasConnect := false
		hasPreamble := false
		for _, r := range reqs2 {
			if r.Method == http.MethodConnect {
				hasConnect = true
			} else if r.Method == http.MethodGet || r.Method == http.MethodHead {
				hasPreamble = true
			}
		}
		return hasConnect && hasPreamble
	}, 3*time.Second, 20*time.Millisecond)

	for _, r := range srv.snapshot() {
		require.Equal(t, connID, r.ConnID, "reuse must share the same H2 session")
	}
}

func TestNaivePreambleH2ConcurrentInitialConnect(t *testing.T) {
	srv := startPreambleH2Server(t, func(s *preambleTestServer) {
		s.rootDelay = 150 * time.Millisecond
	})
	client := srv.newClient(t, cronet.NaiveClientOptions{})

	const n = 5
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			conn, err := client.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", uint16(8000+idx)))
			if err != nil {
				errs <- err
				return
			}
			defer conn.Close()
			payload := []byte(fmt.Sprintf("stream-%d", idx))
			if _, err := conn.Write(payload); err != nil {
				errs <- err
				return
			}
			buf := make([]byte, len(payload))
			if _, err := io.ReadFull(conn, buf); err != nil {
				errs <- err
				return
			}
			if string(buf) != string(payload) {
				errs <- fmt.Errorf("mismatch: %q vs %q", buf, payload)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	reqs := srv.snapshot()
	rootCount := 0
	connectCount := 0
	connID := reqs[0].ConnID
	for _, r := range reqs {
		require.Equal(t, connID, r.ConnID)
		if r.Method == http.MethodGet && r.Path == "/" {
			rootCount++
		}
		if r.Method == http.MethodConnect {
			connectCount++
		}
	}
	require.Equal(t, 1, rootCount, "concurrent initial connects must trigger only one root preamble")
	require.Equal(t, n, connectCount)
}

func TestNaivePreambleH2CancelWhileWaiting(t *testing.T) {
	block := make(chan struct{})
	srv := startPreambleH2Server(t, func(s *preambleTestServer) {
		s.rootBlock = block
	})
	client := srv.newClient(t, cronet.NaiveClientOptions{})

	cancelCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := client.DialContext(cancelCtx, N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", 80))
	require.Error(t, err)

	close(block)

	conn, err := client.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", 80))
	require.NoError(t, err)
	roundTripConn(t, conn, []byte("after cancel"))
	require.NoError(t, conn.Close())
}

func TestNaivePreambleH2TimeoutFallback(t *testing.T) {
	srv := startPreambleH2Server(t, func(s *preambleTestServer) {
		s.rootHang = true
	})
	client := srv.newClient(t, cronet.NaiveClientOptions{
		TestPreambleTimeout: 150 * time.Millisecond,
	})

	start := time.Now()
	conn, err := client.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", 80))
	require.NoError(t, err)
	elapsed := time.Since(start)
	require.GreaterOrEqual(t, elapsed, 120*time.Millisecond)
	require.Less(t, elapsed, 3*time.Second)
	roundTripConn(t, conn, []byte("after preamble timeout"))
	require.NoError(t, conn.Close())
}

func TestNaivePreambleH2Rotation(t *testing.T) {
	srv := startPreambleH2Server(t, nil)
	client := srv.newClient(t, cronet.NaiveClientOptions{
		ConnectionRotationInterval: 250 * time.Millisecond,
	})

	conn1, err := client.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", 80))
	require.NoError(t, err)
	defer conn1.Close()
	roundTripConn(t, conn1, []byte("before rotate"))

	reqs1 := srv.snapshot()
	require.NotEmpty(t, reqs1)
	firstConnID := reqs1[0].ConnID

	time.Sleep(320 * time.Millisecond)

	beforeSecond := len(srv.snapshot())
	conn2, err := client.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", 80))
	require.NoError(t, err)
	defer conn2.Close()
	roundTripConn(t, conn2, []byte("after rotate"))

	roundTripConn(t, conn1, []byte("still alive on old session"))

	reqs2 := srv.snapshot()[beforeSecond:]
	var rotatedRootConnID, rotatedConnectConnID int64
	for _, r := range reqs2 {
		if r.Method == http.MethodGet && r.Path == "/" && rotatedRootConnID == 0 {
			rotatedRootConnID = r.ConnID
		}
		if r.Method == http.MethodConnect && rotatedConnectConnID == 0 {
			rotatedConnectConnID = r.ConnID
		}
	}
	require.NotZero(t, rotatedRootConnID)
	require.NotEqual(t, firstConnID, rotatedRootConnID, "rotation must open a new H2 session")
	require.Equal(t, rotatedRootConnID, rotatedConnectConnID, "rotated CONNECT must share the new preamble session")
}

func TestNaivePreambleH2PoolResetWhileWaiting(t *testing.T) {
	block := make(chan struct{})
	srv := startPreambleH2Server(t, func(s *preambleTestServer) {
		s.rootBlock = block
	})
	client := srv.newClient(t, cronet.NaiveClientOptions{})

	dialErrCh := make(chan error, 1)
	go func() {
		_, err := client.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", 80))
		dialErrCh <- err
	}()

	select {
	case <-srv.rootEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("root preamble did not reach server")
	}

	client.CloseAllConnections()

	select {
	case err := <-dialErrCh:
		require.Error(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("waiting CONNECT did not abort on CloseAllConnections")
	}

	close(block)

	conn, err := client.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", 80))
	require.NoError(t, err)
	roundTripConn(t, conn, []byte("after pool reset"))
	require.NoError(t, conn.Close())
}

func TestNaivePreambleSingleEngineSlots(t *testing.T) {
	srv := startPreambleH2Server(t, nil)
	client := srv.newClient(t, cronet.NaiveClientOptions{
		InsecureConcurrency:   2,
		TestForceSingleEngine: true,
	})

	for i := 0; i < 4; i++ {
		conn, err := client.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", uint16(9000+i)))
		require.NoError(t, err)
		roundTripConn(t, conn, []byte("slot-data"))
		require.NoError(t, conn.Close())
	}

	connIDsWithRoot := map[int64]bool{}
	connIDsWithConnect := map[int64]bool{}
	for _, r := range srv.snapshot() {
		if r.Method == http.MethodGet && r.Path == "/" {
			connIDsWithRoot[r.ConnID] = true
		}
		if r.Method == http.MethodConnect {
			connIDsWithConnect[r.ConnID] = true
		}
	}
	require.Len(t, connIDsWithConnect, 2, "expected 2 distinct H2 sessions for 2 logical slots")
	require.Equal(t, connIDsWithConnect, connIDsWithRoot, "each logical slot must run preamble on its own session")
}

func TestNaivePreambleClientAuthRetryPreservesSlotAndNoDuplicate(t *testing.T) {
	srv := startPreambleH2Server(t, func(s *preambleTestServer) {
		s.clientAuth = tls.RequestClientCert
	})
	client := srv.newClient(t, cronet.NaiveClientOptions{
		InsecureConcurrency:   2,
		TestForceSingleEngine: true,
	})

	for i := 0; i < 2; i++ {
		conn, err := client.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", uint16(9100+i)))
		require.NoError(t, err)
		roundTripConn(t, conn, []byte("client-auth-retry"))
		require.NoError(t, conn.Close())
	}

	rootCountByConn := map[int64]int{}
	connectConnIDs := map[int64]bool{}
	for _, r := range srv.snapshot() {
		if r.Method == http.MethodGet && r.Path == "/" {
			rootCountByConn[r.ConnID]++
		}
		if r.Method == http.MethodConnect {
			connectConnIDs[r.ConnID] = true
		}
	}
	require.Len(t, connectConnIDs, 2, "client auth retry must preserve logical slot isolation keys")
	require.Len(t, rootCountByConn, 2)
	for connID := range connectConnIDs {
		require.Equal(t, 1, rootCountByConn[connID], "client auth retry must not duplicate root preamble")
	}
}

func TestNonNaiveEngineDoesNotSendPreamble(t *testing.T) {
	srv := startPreambleH2Server(t, nil)

	engine := cronet.NewEngine()
	require.True(t, engine.SetTrustedRootCertificates(string(srv.caPEM)))
	params := cronet.NewEngineParams()
	params.SetEnableQuic(false)
	params.SetEnableHTTP2(true)
	require.NoError(t, params.SetHostResolverRules("MAP example.org 127.0.0.1"))
	require.Equal(t, cronet.ResultSuccess, engine.StartWithParams(params))
	params.Destroy()
	defer func() {
		engine.Shutdown()
		engine.Destroy()
	}()

	conn := engine.StreamEngine().CreateConn(context.Background(), logger.NOP(), true, false)
	headers := map[string]string{
		"-connect-authority":  "127.0.0.1:80",
		"proxy-authorization": "Basic dGVzdDp0ZXN0",
	}
	require.NoError(t, conn.Start("CONNECT", fmt.Sprintf("https://example.org:%d", srv.port), headers, 0, false))
	respHeaders, err := conn.WaitForHeaders()
	require.NoError(t, err)
	require.Equal(t, "200", respHeaders[":status"])
	require.NoError(t, conn.Close())

	reqs := srv.snapshot()
	require.Len(t, reqs, 1)
	require.Equal(t, http.MethodConnect, reqs[0].Method)
}

func TestNaivePreambleQUICSameSession(t *testing.T) {
	naiveQUICServerPort := reserveUDPPort(t)
	caPem, certPem, keyPem := generateCertificate(t, "example.org")
	caPemContent, err := os.ReadFile(caPem)
	require.NoError(t, err)

	startNaiveQUICServer(t, certPem, keyPem, naiveQUICServerPort)

	client, err := cronet.NewNaiveClient(cronet.NaiveClientOptions{
		ServerAddress:           M.ParseSocksaddrHostPort("127.0.0.1", naiveQUICServerPort),
		ServerName:              "example.org",
		Username:                "test",
		Password:                "test",
		TrustedRootCertificates: string(caPemContent),
		DNSResolver:             localhostDNSResolverWithHTTPSResponse(t, naiveQUICServerPort, []string{"h3"}),
		QUIC:                    true,
	})
	require.NoError(t, err)
	require.NoError(t, client.Start())
	t.Cleanup(func() { client.Close() })

	netLogPath := startNetLogForTest(t, client, "quic_preamble_same_session.json", true)

	echoPort := reserveTCPPort(t)
	startEchoServer(t, echoPort)

	conn1, err := client.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", echoPort))
	require.NoError(t, err)
	roundTripConn(t, conn1, []byte("quic-preamble-1"))
	require.NoError(t, conn1.Close())

	conn2, err := client.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", echoPort))
	require.NoError(t, err)
	roundTripConn(t, conn2, []byte("quic-preamble-2"))
	require.NoError(t, conn2.Close())

	client.Engine().StopNetLog()
	logContent, err := os.ReadFile(netLogPath)
	require.NoError(t, err)

	var netLog struct {
		Constants struct {
			LogEventTypes map[string]int `json:"logEventTypes"`
		} `json:"constants"`
		Events []struct {
			Type   int `json:"type"`
			Source struct {
				ID int `json:"id"`
			} `json:"source"`
			Params json.RawMessage `json:"params"`
		} `json:"events"`
	}
	require.NoError(t, json.Unmarshal(logContent, &netLog))

	headersSentType, ok := netLog.Constants.LogEventTypes["HTTP3_HEADERS_SENT"]
	require.True(t, ok)

	type h3Req struct {
		sourceID int
		method   string
	}
	var sent []h3Req
	for _, ev := range netLog.Events {
		if ev.Type != headersSentType {
			continue
		}
		var params struct {
			Headers []string `json:"headers"`
		}
		if err := json.Unmarshal(ev.Params, &params); err != nil {
			continue
		}
		for _, h := range params.Headers {
			if strings.HasPrefix(h, ":method: ") {
				sent = append(sent, h3Req{
					sourceID: ev.Source.ID,
					method:   strings.TrimPrefix(h, ":method: "),
				})
				break
			}
		}
	}

	require.GreaterOrEqual(t, len(sent), 4, "expected initial GET, first CONNECT, reuse GET, second CONNECT; got %v", sent)
	require.Equal(t, "GET", sent[0].method)
	sessionID := sent[0].sourceID
	connectCount := 0
	getCount := 0
	for _, req := range sent {
		require.Equal(t, sessionID, req.sourceID, "all H3 preamble and CONNECT streams must share one QUIC session")
		switch req.method {
		case "GET":
			getCount++
		case "CONNECT":
			connectCount++
		}
	}
	require.GreaterOrEqual(t, getCount, 2)
	require.Equal(t, 2, connectCount)
}
