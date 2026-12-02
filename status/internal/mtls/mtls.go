// mtls -> lo que necesita un servicio pa exigir certificado a quien le habla
// mismo archivo en backend, events y status igual que consul.go
// basado en el server/main.go del K8_Lab del profe
package mtls

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// cuantos handshakes rechazo el servidor, ej cliente sin certificado, expirado o de otra CA
// es lo que se ve en el panel pa demostrar que el mtls esta funcionando
var handshakeFailures = promauto.NewCounter(prometheus.CounterOpts{
	Name: "mtls_handshake_failures_total",
	Help: "handshakes mtls rechazados",
})

// carpeta donde kubernetes monta el Secret con los certificados
// vacia = mtls apagado y el servicio funciona como en docker compose
func Dir() string {
	return strings.TrimSpace(os.Getenv("TLS_CERT_DIR"))
}

// los 3 archivos que trae cada Secret
//
//	tls.crt -> el certificado de este servicio
//	tls.key -> su llave privada
//	ca.crt  -> la CA que firmo a todos, con ella se revisa a los demas
func loadPool(path string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s no tiene ningun certificado valido", path)
	}
	return pool, nil
}

// config del SERVIDOR
// RequireAndVerifyClientCert -> el que llega sin certificado, o con uno que no firmo nuestra CA, se rechaza en el handshake
// y TLS 1.3 de minimo
func ServerConfig(dir string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	if err != nil {
		return nil, fmt.Errorf("cargando certificado del servidor: %w", err)
	}
	pool, err := loadPool(filepath.Join(dir, "ca.crt"))
	if err != nil {
		return nil, fmt.Errorf("cargando la CA: %w", err)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
		MinVersion:   tls.VersionTLS13,
	}, nil
}

// config del CLIENTE, la usa el middleware
// serverName es el nombre que debe traer el certificado del servidor
// hay que fijarlo a mano pq se conecta a la IP del pod y no al nombre del Service
func ClientConfig(dir, serverName string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	if err != nil {
		return nil, fmt.Errorf("cargando certificado del cliente: %w", err)
	}
	pool, err := loadPool(filepath.Join(dir, "ca.crt"))
	if err != nil {
		return nil, fmt.Errorf("cargando la CA: %w", err)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		RootCAs:      pool,
		ServerName:   serverName,
		MinVersion:   tls.VersionTLS13,
	}, nil
}

// que la CA lo haya firmado no basta pq cualquier certificado de la CA entraria
// aqui ademas se revisa QUIEN es por el CN del certificado
// 403 si el certificado es valido pero no es el que esperamos
func RequireCN(allowed string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
				http.Error(w, "se requiere certificado de cliente", http.StatusUnauthorized)
				return
			}
			cn := r.TLS.PeerCertificates[0].Subject.CommonName
			if cn != allowed {
				log.Printf("mtls: rechazado cn=%q, solo acepto %q", cn, allowed)
				http.Error(w, "identidad no autorizada", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// los handshakes rechazados no dejan rastro por defecto
// http.Server los manda a su ErrorLog y aqui se mandan al log normal
func ErrorLogger() *log.Logger {
	return log.New(errorWriter{}, "", 0)
}

type errorWriter struct{}

func (errorWriter) Write(p []byte) (int, error) {
	msg := strings.TrimSpace(string(p))
	if strings.Contains(msg, "TLS handshake error") {
		handshakeFailures.Inc()
	}
	log.Printf("mtls: %s", msg)
	return len(p), nil
}
