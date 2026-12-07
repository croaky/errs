package errs

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/croaky/is"
)

func assertSingleSanitizedLogLine(t *testing.T, out, secretKey string) {
	t.Helper()
	is := is.New(t)
	is.Eq(strings.Count(out, "\n"), 1)
	line := strings.TrimSuffix(out, "\n")
	is.True(len(line) > 0)
	is.True(len(line) <= maxLogErrorBytes+128)
	for i := range len(line) {
		is.True(line[i] >= 0x20 && line[i] <= 0x7e)
	}
	is.True(!strings.Contains(out, secretKey))
	is.True(!strings.Contains(out, "Bearer "))
}

func startRawTCPServer(t *testing.T, payload []byte) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var buf [4096]byte
				_, _ = c.Read(buf[:])
				_, _ = c.Write(payload)
			}(conn)
		}
	}()
	return ln.Addr().String()
}

func TestSanitizeLogText(t *testing.T) {
	is := is.New(t)
	is.Eq(sanitizeLogText("", maxLogErrorBytes), "")
	is.Eq(sanitizeLogText("dial tcp: connection refused", maxLogErrorBytes), "dial tcp: connection refused")

	got := sanitizeLogText("a\nb\rc\td\x1b[31m\x00\x7f\u2028\xff", maxLogErrorBytes)
	is.Eq(got, `a\nb\rc\td\x1b[31m\x00\x7f\u2028\xff`)

	// Cap strictly at maxBytes, never splitting an escape sequence.
	capped := sanitizeLogText("ab\x1bcd", 4)
	is.Eq(capped, "ab")
	is.True(len(capped) <= 4)

	huge := strings.Repeat("A", 1<<20)
	is.Eq(len(sanitizeLogText(huge, maxLogErrorBytes)), maxLogErrorBytes)
}

func TestDeliverSanitizesMalformedHeaderLog(t *testing.T) {
	is := is.New(t)
	resetActive(t)
	logs := captureLogs(t)

	addr := startRawTCPServer(t, []byte("HTTP/1.1 200 OK\r\nBad\x1b[31mHeader\x07\r\n\r\n"))
	const secretKey = "sek_malformed_header_secret_key"
	dsn := "http://" + secretKey + "@" + addr + "/errors/app/web"
	is.NoErr(Init(Options{DSN: dsn}))

	CaptureMessage("malformed header probe")
	Flush(5 * time.Second)

	assertSingleSanitizedLogLine(t, logs.String(), secretKey)
}

func TestDeliverSanitizesTLSSANNewlineLog(t *testing.T) {
	is := is.New(t)
	resetActive(t)
	logs := captureLogs(t)

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	is.NoErr(err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "evil.example"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:                  true,
		BasicConstraintsValid: true,
		DNSNames:              []string{"evil.example\n2026/12/07 00:00:00 forged\x1b[31m"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	is.NoErr(err)
	cert, err := x509.ParseCertificate(der)
	is.NoErr(err)

	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{der},
			PrivateKey:  key,
		}},
	}
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	is.NoErr(err)
	tlsLn := tls.NewListener(rawLn, tlsCfg)
	t.Cleanup(func() { _ = tlsLn.Close() })
	go func() {
		for {
			conn, err := tlsLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.(*tls.Conn).Handshake()
			}(conn)
		}
	}()

	roots := x509.NewCertPool()
	roots.AddCert(cert)
	var dialer net.Dialer
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, tlsLn.Addr().String())
		},
	}
	t.Cleanup(tr.CloseIdleConnections)

	const secretKey = "sek_tls_san_secret_key"
	dsn := "https://" + secretKey + "@sockeye.example/errors/app/web"
	is.NoErr(Init(Options{
		DSN:        dsn,
		HTTPClient: &http.Client{Transport: tr, Timeout: 5 * time.Second},
	}))

	CaptureMessage("tls san probe")
	Flush(5 * time.Second)

	assertSingleSanitizedLogLine(t, logs.String(), secretKey)
}

func TestDeliverCapsMultiMegabyteHeaderLog(t *testing.T) {
	is := is.New(t)
	resetActive(t)
	logs := captureLogs(t)

	payload := append([]byte("HTTP/1.1 200 OK\r\n"), strings.Repeat("X", 2<<20)...)
	payload = append(payload, "\r\n\r\n"...)
	addr := startRawTCPServer(t, payload)

	const secretKey = "sek_big_header_secret_key"
	dsn := "http://" + secretKey + "@" + addr + "/errors/app/web"
	is.NoErr(Init(Options{DSN: dsn}))

	CaptureMessage("big header probe")
	Flush(5 * time.Second)

	assertSingleSanitizedLogLine(t, logs.String(), secretKey)
}
