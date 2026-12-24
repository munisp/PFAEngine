// tls.go — opt-in TLS for the shared server layer (Wave 3 transport
// security, NDPA/PenCom). TLS is enabled purely by environment:
// TLS_CERT_FILE + TLS_KEY_FILE point at a PEM cert/key pair (see
// scripts/gen-dev-certs.sh for a local dev pair; cert-manager in k8s for
// production). When they are unset the server falls back to plaintext with
// a loud warning so local dev still works — never acceptable in production.
package httpsrv

import (
	"crypto/tls"
	"log"
	"net/http"
	"os"
)

// TLSFromEnv reads TLS_CERT_FILE and TLS_KEY_FILE. ok is false when either
// is unset — callers then keep plaintext (dev) and log a warning.
func TLSFromEnv() (cert, key string, ok bool) {
	cert, key = os.Getenv("TLS_CERT_FILE"), os.Getenv("TLS_KEY_FILE")
	if cert == "" || key == "" {
		return "", "", false
	}
	return cert, key, true
}

// ListenAndServeTLS is http.Server.ListenAndServeTLS with a sane floor:
// TLS 1.2 minimum unless the caller already pinned a higher version.
func ListenAndServeTLS(srv *http.Server, certFile, keyFile string) error {
	if srv.TLSConfig == nil {
		srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	} else if srv.TLSConfig.MinVersion == 0 {
		srv.TLSConfig.MinVersion = tls.VersionTLS12
	}
	return srv.ListenAndServeTLS(certFile, keyFile)
}

// listenAndServe picks the transport from the environment: TLS when
// TLS_CERT_FILE/TLS_KEY_FILE are both set, plaintext (with a loud warning)
// otherwise. Dev mode is the only acceptable plaintext mode; production
// deployments must set the TLS pair (docs/TLS.md).
func (s *Server) listenAndServe() error {
	cert, key, ok := TLSFromEnv()
	if !ok {
		log.Printf("[%s] WARNING: TLS_CERT_FILE/TLS_KEY_FILE unset — serving PLAINTEXT HTTP (dev only; production requires TLS)", s.name)
		return s.srv.ListenAndServe()
	}
	log.Printf("[%s] TLS enabled (cert %s)", s.name, cert)
	return ListenAndServeTLS(s.srv, cert, key)
}
