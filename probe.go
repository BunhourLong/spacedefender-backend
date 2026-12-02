package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/webtransport-go"
)

// probe plays a short run over WebTransport like a browser guest would:
// probe <https://host:port> <room> <token> <cert-hash>. The token must be the host's.
func probe(args []string) int {
	if len(args) != 4 {
		fmt.Println("usage: server probe <https://host:port> <room> <host token> <cert sha-256 base64>")
		return 2
	}
	if err := runProbe(args[0], args[1], args[2], args[3]); err != nil {
		fmt.Println("UDP gameplay check failed:", err)
		return 1
	}
	return 0
}

func runProbe(base, room, token, hash string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sess, err := dial(ctx, base, hash)
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	defer sess.CloseWithError(0, "probe done")
	str, err := sess.OpenStreamSync(ctx)
	if err != nil {
		return err
	}
	send := func(v any) error { _, err := str.Write(append(mustJSON(v), '\n')); return err }
	lines := bufio.NewScanner(str)
	next := func(kind string) (map[string]any, error) {
		for lines.Scan() {
			var m map[string]any
			if json.Unmarshal(lines.Bytes(), &m) == nil && m["t"] == kind {
				return m, nil
			}
			if m["t"] == "error" || m["t"] == "reject" {
				return nil, fmt.Errorf("server said %s", lines.Text())
			}
		}
		return nil, fmt.Errorf("stream ended waiting for %q: %v", kind, lines.Err())
	}
	if err := send(map[string]string{"t": "hello", "room": room, "token": token}); err != nil {
		return err
	}
	if _, err := next("welcome"); err != nil {
		return err
	}
	seq := uint32(0)
	input := func(keys int) error {
		seq++
		return sess.SendDatagram(mustJSON(map[string]any{"s": seq, "i": [][3]float64{{float64(keys), 0, 0}}}))
	}
	// The host may only start once its datagram path is confirmed, as in the lobby.
	if err := input(0); err != nil {
		return err
	}
	if _, err := sess.ReceiveDatagram(ctx); err != nil {
		return fmt.Errorf("no snapshot datagram: %w", err)
	}
	if err := send(map[string]string{"t": "start", "mode": "range", "map": "orbital"}); err != nil {
		return err
	}
	run, err := next("run")
	if err != nil {
		return err
	}
	go func() {
		for range time.Tick(time.Second / tickRate) {
			if input(1) != nil { // hold W
				return
			}
		}
	}()
	var snap struct {
		K int64        `json:"k"`
		A uint32       `json:"a"`
		P [][6]float64 `json:"p"`
	}
	for snap.A < 20 || len(snap.P) == 0 || snap.P[0][2] <= 100 {
		data, err := sess.ReceiveDatagram(ctx)
		if err != nil {
			return fmt.Errorf("waiting for movement snapshot: %w", err)
		}
		_ = json.Unmarshal(data, &snap)
	}
	if err := send(map[string]any{"t": "fire", "id": 1, "tick": snap.K, "seq": snap.A, "w": "handgun", "d": [3]float64{0, 0, 1}}); err != nil {
		return err
	}
	if _, err := next("shot"); err != nil {
		return err
	}
	fmt.Printf("UDP gameplay check passed: run started at tick %v, server moved the probe to z=%.0f by input %d (tick %d), shot confirmed.\n",
		run["start"], snap.P[0][2], snap.A, snap.K)
	return nil
}

// dial opens a WebTransport session to base, pinning the certificate hash like a browser.
func dial(ctx context.Context, base, hash string) (*webtransport.Session, error) {
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	d := &webtransport.Transport{
		QUICConfig: &quic.Config{EnableDatagrams: true, EnableStreamResetPartialDelivery: true},
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true, VerifyConnection: func(cs tls.ConnectionState) error {
			// Pin the certificate hash exactly as browsers do with serverCertificateHashes.
			if len(cs.PeerCertificates) == 0 {
				return errors.New("no certificate")
			}
			if sum := sha256.Sum256(cs.PeerCertificates[0].Raw); base64.StdEncoding.EncodeToString(sum[:]) != hash {
				return errors.New("certificate hash mismatch")
			}
			return nil
		}},
	}
	_, sess, err := d.Dial(ctx, base+"/wt", http.Header{"Origin": {"https://" + u.Host}})
	return sess, err
}
