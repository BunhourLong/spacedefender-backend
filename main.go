package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"
)

func main() {
	addr := flag.String("addr", ":8443", "TCP (HTTPS) and UDP (HTTP/3, WebTransport) listen address; port 0 picks a free port")
	static := flag.String("static", "", "serve the browser client from this directory (e.g. ../space-defender-frontend)")
	seed := flag.Uint64("map-seed", 0, "fixed unsigned 32-bit survival map seed (0 chooses a new seed each round)")
	cfg := config{}
	flag.DurationVar(&cfg.seatGrace, "seat-grace", 90*time.Second, "how long a disconnected guest keeps their seat and score")
	flag.DurationVar(&cfg.emptyTTL, "empty-ttl", 2*time.Minute, "how long a room with nobody connected survives")
	flag.DurationVar(&cfg.runLength, "run", 60*time.Second, "length of a range run or time until survival closes")
	if len(os.Args) > 1 && os.Args[1] == "probe" {
		os.Exit(probe(os.Args[2:]))
	}
	flag.Parse()
	if cfg.runLength < 5*time.Second || cfg.runLength > 10*time.Minute {
		log.Fatal("-run must be between 5s and 10m")
	}
	if *seed > uint64(^uint32(0)) {
		log.Fatal("-map-seed must fit in an unsigned 32-bit integer")
	}
	cfg.mapSeed = uint32(*seed)

	cert, hash, err := selfSigned(time.Now())
	if err != nil {
		log.Fatal(err)
	}
	udp, tcp, err := listen(*addr)
	if err != nil {
		log.Fatal(err)
	}
	s := newServer(cfg, hash, *static)
	port := tcp.Addr().(*net.TCPAddr).Port
	fmt.Printf("Space Defender server: HTTPS on TCP %d, WebTransport (HTTP/3, QUIC) on UDP %d\n", port, port)
	hosts := []string{"localhost"}
	if h, _, _ := net.SplitHostPort(*addr); h != "" && h != "0.0.0.0" && h != "::" {
		hosts = []string{h}
	} else {
		hosts = append(hosts, lanIPs()...)
	}
	for _, host := range hosts {
		fmt.Printf("  open https://%s\n", net.JoinHostPort(host, fmt.Sprint(port)))
	}
	fmt.Printf("  certificate sha-256 %s (self-signed, valid 13 days, regenerated each start)\n", base64.StdEncoding.EncodeToString(hash[:]))

	log.Fatal(s.serve(udp, tcp, cert))
}

// serve runs HTTPS on tcp and HTTP/3 with WebTransport on udp until one fails.
func (s *server) serve(udp net.PacketConn, tcp net.Listener, cert tls.Certificate) error {
	tlsConf := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
	s.wt.H3 = &http3.Server{
		Handler:    s.mux,
		TLSConfig:  http3.ConfigureTLSConfig(tlsConf),
		QUICConfig: &quic.Config{EnableDatagrams: true, MaxIdleTimeout: 15 * time.Second, KeepAlivePeriod: 5 * time.Second},
	}
	webtransport.ConfigureHTTP3Server(s.wt.H3)
	https := &http.Server{Handler: s.mux, TLSConfig: tlsConf, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: time.Minute}
	errs := make(chan error, 2)
	go func() { errs <- s.wt.Serve(udp) }()
	go func() { errs <- https.ServeTLS(tcp, "", "") }()
	return <-errs
}

// listen binds TCP and UDP on the same port so the page origin and the WebTransport URL match.
func listen(addr string) (net.PacketConn, net.Listener, error) {
	for range 20 {
		udp, err := net.ListenPacket("udp", addr)
		if err != nil {
			return nil, nil, err
		}
		host, _, _ := net.SplitHostPort(addr)
		tcp, err := net.Listen("tcp", net.JoinHostPort(host, fmt.Sprint(udp.LocalAddr().(*net.UDPAddr).Port)))
		if err == nil {
			return udp, tcp, nil
		}
		udp.Close()
		if !strings.HasSuffix(addr, ":0") {
			return nil, nil, err
		}
	}
	return nil, nil, errors.New("no free port with both TCP and UDP available")
}

// selfSigned makes the ECDSA P-256 certificate shared by HTTPS and WebTransport.
//
// shortcut: browsers accept it for WebTransport through serverCertificateHashes
// (Chrome/Edge/Firefox), which requires ECDSA and a validity under 14 days, so it
// is regenerated on every start and LAN devices click through one HTTPS warning.
// Replace it with a CA-issued certificate (e.g. Let's Encrypt) for internet hosting.
func selfSigned(now time.Time) (tls.Certificate, [32]byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, [32]byte{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return tls.Certificate{}, [32]byte{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "Space Defender local server"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(13 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	for _, ip := range lanIPs() {
		tmpl.IPAddresses = append(tmpl.IPAddresses, net.ParseIP(ip))
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, [32]byte{}, err
	}
	leaf, err := x509.ParseCertificate(der)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, sha256.Sum256(der), err
}

func lanIPs() []string {
	var ips []string
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && n.IP.IsPrivate() {
			ips = append(ips, n.IP.String())
		}
	}
	return ips
}

type server struct {
	rooms    *registry
	certHash string
	wt       *webtransport.Server
	mux      *http.ServeMux
}

func newServer(cfg config, hash [32]byte, static string) *server {
	s := &server{rooms: newRegistry(cfg), certHash: base64.StdEncoding.EncodeToString(hash[:]), mux: http.NewServeMux()}
	s.wt = &webtransport.Server{CheckOrigin: sameOrigin}
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	s.mux.HandleFunc("POST /api/rooms", s.createRoom)
	s.mux.HandleFunc("POST /api/rooms/{id}/join", s.joinRoom)
	s.mux.HandleFunc("CONNECT /wt", s.serveWT)
	if static != "" {
		s.mux.Handle("GET /", staticFiles(static))
	}
	return s
}

// sameOrigin only admits pages served by this server (same scheme, host and port).
// shortcut: a separately hosted client (e.g. Vercel) needs an explicit origin allowlist here.
func sameOrigin(r *http.Request) bool {
	u, err := url.Parse(r.Header.Get("Origin"))
	return err == nil && u.Scheme == "https" && strings.EqualFold(u.Host, r.Host)
}

// staticFiles serves only the game's public files, never dotfiles, tests or node_modules.
func staticFiles(dir string) http.Handler {
	files := http.FileServer(http.Dir(dir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p != "/" && p != "/index.html" && !strings.HasPrefix(p, "/js/") && !strings.HasPrefix(p, "/css/") ||
			strings.Contains(p, "..") || strings.Contains(filepath.Base(p), "~") || p != "/" && strings.HasSuffix(p, "/") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'")
		files.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *server) admitted(w http.ResponseWriter, a admission, err error, status int) {
	codes := map[error]int{errUnknown: http.StatusNotFound, errExpired: http.StatusGone,
		errFull: http.StatusConflict, errPlaying: http.StatusConflict, errBusy: http.StatusServiceUnavailable}
	if err != nil {
		writeJSON(w, codes[err], map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, status, map[string]any{"room": a.Room, "seat": a.Seat, "token": a.Token,
		"certHash": s.certHash, "wt": "/wt"})
}

// shortcut: no per-client rate limit on room creation; the room cap (256) and the
// empty-room expiry bound the damage on a LAN. Add a per-IP limiter before internet hosting.
func (s *server) createRoom(w http.ResponseWriter, _ *http.Request) {
	a, err := s.rooms.create(time.Now())
	s.admitted(w, a, err, http.StatusCreated)
}

func (s *server) joinRoom(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token string `json:"token"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request"})
		return
	}
	a, err := s.rooms.join(strings.ToUpper(r.PathValue("id")), body.Token, time.Now())
	s.admitted(w, a, err, http.StatusOK)
}

// serveWT runs one WebTransport session: a hello on the first bidirectional
// stream attaches it to a seat, then the stream carries reliable JSON lines
// both ways and datagrams carry movement (up) and snapshots (down).
func (s *server) serveWT(w http.ResponseWriter, r *http.Request) {
	sess, err := s.wt.Upgrade(w, r)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithCancel(sess.Context())
	defer cancel()
	var once sync.Once
	c := &client{reliable: make(chan []byte, 256), datagram: make(chan []byte, 4)}
	c.kick = func(reason string) {
		once.Do(func() {
			_ = sess.CloseWithError(1, reason)
			cancel()
		})
	}
	defer c.kick("closed")

	helloBy := time.Now().Add(helloTimeout)
	helloCtx, helloDone := context.WithDeadline(ctx, helloBy)
	str, err := sess.AcceptStream(helloCtx)
	helloDone()
	if err != nil {
		return
	}
	_ = str.SetReadDeadline(helloBy) // the hello line itself must also arrive in time
	lines := bufio.NewReaderSize(str, 1024)
	line, err := lines.ReadSlice('\n')
	var hello struct {
		T, Room, Token string
	}
	if err != nil || json.Unmarshal(line, &hello) != nil || hello.T != "hello" || !validRoomID(hello.Room) {
		return
	}
	room, err := s.rooms.lookup(hello.Room)
	if err == nil {
		_, err = room.attach(hello.Token, c, time.Now())
	}
	if err != nil {
		_, _ = str.Write(append(mustJSON(map[string]string{"t": "error", "error": err.Error()}), '\n'))
		_ = str.Close()
		<-time.After(200 * time.Millisecond) // let the refusal reach the client before closing
		return
	}
	_ = str.SetReadDeadline(time.Time{})
	defer func() { room.detach(c, false, time.Now()) }() // the time the session ends, not starts

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case msg := <-c.reliable:
				if _, err := str.Write(append(msg, '\n')); err != nil {
					c.kick("write")
					return
				}
			}
		}
	}()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case msg := <-c.datagram:
				_ = sess.SendDatagram(msg)
			}
		}
	}()
	go func() {
		budget, last := 60.0, time.Now()
		for {
			data, err := sess.ReceiveDatagram(ctx)
			if err != nil {
				return
			}
			now := time.Now()
			budget = min(60, budget+now.Sub(last).Seconds()*60)
			last = now
			if budget >= 1 { // shortcut: excess datagrams are dropped, not penalised; disconnect floods before internet hosting
				budget--
				room.datagram(c, data)
			}
		}
	}()

	budget, last := 40.0, time.Now()
	for {
		line, err := lines.ReadSlice('\n')
		if err != nil {
			return // includes oversized lines (bufio.ErrBufferFull)
		}
		now := time.Now()
		budget = min(40, budget+now.Sub(last).Seconds()*40)
		last = now
		if budget--; budget < 0 {
			c.kick("rate")
			return
		}
		var a action
		if json.Unmarshal(line, &a) != nil || !room.act(c, a, now) {
			return
		}
	}
}

// helloTimeout bounds how long a session may take to identify itself.
var helloTimeout = 5 * time.Second
