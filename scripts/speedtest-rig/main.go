// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

// Command speedtest-rig is a fake Speedtest.net for live runs of netronome without the network.
//
// It is an HTTP proxy that answers www.speedtest.net and its test servers itself and refuses every other host.
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	catalogueHost = "www.speedtest.net"

	servers = `[
{"id":"1001","name":"Near","sponsor":"Rig One","host":"server-1.test:8080","url":"http://server-1.test:8080/speedtest/upload.php","country":"Norway","distance":10,"lat":"59.9","lon":"10.7"},
{"id":"1002","name":"Far","sponsor":"Rig Two","host":"server-2.test:8080","url":"http://server-2.test:8080/speedtest/upload.php","country":"Sweden","distance":400,"lat":"59.3","lon":"18.1"}]`

	userInfo = `<?xml version="1.0" encoding="UTF-8"?>
<settings><client ip="192.0.2.1" lat="59.9" lon="10.7" isp="Rig ISP" country="NO"/></settings>`
)

func main() {
	addr := flag.String("addr", "127.0.0.1:18080", "proxy address")
	caPath := flag.String("ca", "ca.pem", "file for the certificate that netronome must trust")
	rate := flag.Int("rate", 48, "speed of each connection in Mbps")
	broken := flag.String("broken", "", "comma-separated server IDs whose uploads fail")
	flag.Parse()
	if *rate <= 0 {
		log.Fatal("-rate must be above 0")
	}

	cert, err := newCertificate(*caPath)
	if err != nil {
		log.Fatal(err)
	}
	fails := map[string]bool{}
	for id := range strings.SplitSeq(*broken, ",") {
		fails[map[string]string{"1001": "server-1.test:8080", "1002": "server-2.test:8080"}[id]] = true
	}

	rig := &proxy{cert: cert, bytesPerSecond: *rate * 1_000_000 / 8, fails: fails}
	log.Printf("HTTP_PROXY and HTTPS_PROXY: http://%s, SSL_CERT_FILE: %s", *addr, *caPath)
	server := &http.Server{Addr: *addr, Handler: rig, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(server.ListenAndServe())
}

type proxy struct {
	cert           tls.Certificate
	bytesPerSecond int
	fails          map[string]bool
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	log.Printf("%s %q %q", r.Method, r.Host, r.URL.Path) //nolint:gosec // %q escapes the request text
	switch {
	case r.Method == http.MethodConnect && r.Host == catalogueHost+":443":
		p.catalogue(w)
	case r.Method != http.MethodConnect && strings.HasSuffix(r.Host, ".test:8080"):
		p.testServer(w, r)
	default:
		http.Error(w, "the rig blocks this host", http.StatusForbidden)
	}
}

func (p *proxy) catalogue(w http.ResponseWriter) {
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		log.Print(err)
		return
	}
	if _, err := io.WriteString(conn, "HTTP/1.1 200 OK\r\n\r\n"); err != nil {
		conn.Close()
		return
	}
	server := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("%s %q %q", r.Method, r.Host, r.URL.Path) //nolint:gosec // %q escapes the request text
		switch r.URL.Path {
		case "/api/js/servers":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, servers)
		case "/speedtest-config.php":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, userInfo)
		default:
			http.NotFound(w, r)
		}
	})}
	tlsConn := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{p.cert}})
	go func() { _ = server.Serve(&oneConn{conn: tlsConn}) }()
}

func (p *proxy) testServer(w http.ResponseWriter, r *http.Request) {
	chunk := make([]byte, 32<<10)
	pause := time.Second * time.Duration(len(chunk)) / time.Duration(p.bytesPerSecond)
	switch {
	case r.Method == http.MethodPost && p.fails[r.Host]:
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(20 * time.Millisecond)
		http.Error(w, "broken", http.StatusInternalServerError)
	case r.Method == http.MethodPost:
		for {
			_, err := io.ReadFull(r.Body, chunk)
			time.Sleep(pause)
			if err != nil {
				break
			}
		}
		fmt.Fprint(w, "size=500")
	case strings.HasSuffix(r.URL.Path, ".jpg"):
		for range 60 {
			if _, err := w.Write(chunk); err != nil {
				return
			}
			time.Sleep(pause)
		}
	default:
		time.Sleep(20 * time.Millisecond)
		fmt.Fprint(w, "test=test")
	}
}

// oneConn is a listener that hands out a single hijacked connection.
type oneConn struct{ conn net.Conn }

func (l *oneConn) Accept() (net.Conn, error) {
	if l.conn == nil {
		return nil, net.ErrClosed
	}
	conn := l.conn
	l.conn = nil
	return conn, nil
}

func (l *oneConn) Close() error   { return nil }
func (l *oneConn) Addr() net.Addr { return &net.TCPAddr{} }

func newCertificate(caPath string) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "speedtest-rig"},
		DNSNames:              []string{catalogueHost},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}
