package httpsrv

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTLSFromEnv(t *testing.T) {
	t.Run("both set", func(t *testing.T) {
		t.Setenv("TLS_CERT_FILE", "/tmp/cert.pem")
		t.Setenv("TLS_KEY_FILE", "/tmp/key.pem")
		cert, key, ok := TLSFromEnv()
		if !ok || cert != "/tmp/cert.pem" || key != "/tmp/key.pem" {
			t.Fatalf("got (%q, %q, %v)", cert, key, ok)
		}
	})
	t.Run("unset", func(t *testing.T) {
		cert, key, ok := TLSFromEnv()
		if ok || cert != "" || key != "" {
			t.Fatalf("got (%q, %q, %v), want plaintext fallback", cert, key, ok)
		}
	})
	t.Run("only cert set", func(t *testing.T) {
		t.Setenv("TLS_CERT_FILE", "/tmp/cert.pem")
		if _, _, ok := TLSFromEnv(); ok {
			t.Fatal("partial TLS config must not enable TLS")
		}
	})
	t.Run("only key set", func(t *testing.T) {
		t.Setenv("TLS_KEY_FILE", "/tmp/key.pem")
		if _, _, ok := TLSFromEnv(); ok {
			t.Fatal("partial TLS config must not enable TLS")
		}
	})
}

// writeDevCert generates a throwaway self-signed cert+key in dir and
// returns their paths.
func writeDevCert(t *testing.T, dir string) (certPath, keyPath string) {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")
	cf, err := os.Create(certPath)
	if err != nil {
		t.Fatal(err)
	}
	defer cf.Close()
	if err := pem.Encode(cf, &pem.Block{Type: "CERTIFICATE", Bytes: der}); err != nil {
		t.Fatal(err)
	}
	kf, err := os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer kf.Close()
	if err := pem.Encode(kf, &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

func TestListenAndServeTLSRoundTrip(t *testing.T) {
	certPath, keyPath := writeDevCert(t, t.TempDir())

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	srv := &http.Server{
		Addr: addr,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("secure"))
		}),
	}
	errCh := make(chan error, 1)
	go func() { errCh <- ListenAndServeTLS(srv, certPath, keyPath) }()
	t.Cleanup(func() { _ = srv.Close() })

	client := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}, //nolint:gosec // self-signed test cert
		Timeout:   5 * time.Second,
	}
	var body string
	for i := 0; i < 50; i++ {
		resp, err := client.Get("https://" + addr + "/")
		if err != nil {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		body = string(b)
		break
	}
	if body != "secure" {
		t.Fatalf("TLS round-trip body = %q, want %q", body, "secure")
	}
	_ = srv.Close()
	if err := <-errCh; err != http.ErrServerClosed {
		t.Fatalf("server error = %v", err)
	}
}

func TestServerRunUsesTLSFromEnv(t *testing.T) {
	certPath, keyPath := writeDevCert(t, t.TempDir())
	t.Setenv("TLS_CERT_FILE", certPath)
	t.Setenv("TLS_KEY_FILE", keyPath)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	s := New("tls-test", addr, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("via-mux"))
	}))
	done := make(chan struct{})
	go func() {
		// The same env-aware transport selection Run uses.
		_ = s.listenAndServe()
		close(done)
	}()
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })

	client := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}, //nolint:gosec // self-signed test cert
		Timeout:   5 * time.Second,
	}
	var code int
	for i := 0; i < 50; i++ {
		resp, err := client.Get("https://" + addr + "/healthz")
		if err != nil {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		code = resp.StatusCode
		resp.Body.Close()
		break
	}
	if code != http.StatusOK {
		t.Fatalf("healthz over TLS status = %d, want 200", code)
	}
}
