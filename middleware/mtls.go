package main

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// lado cliente del mtls, el middleware le habla a los backends presentando su certificado
// los archivos vienen de un Secret montado en TLS_CERT_DIR
//
//	tls.crt -> certificado del middleware, su CN es "middleware" y los backends solo aceptan ese
//	tls.key -> su llave
//	ca.crt  -> la CA que firmo a los backends
//
// se crea UN transport por servicio y se reutiliza
// asi las conexiones se quedan abiertas y no se hace un handshake nuevo en cada peticion
func newMTLSTransport(dir, serverName string) (*http.Transport, error) {
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	if err != nil {
		return nil, fmt.Errorf("cargando certificado del middleware: %w", err)
	}

	caPEM, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	if err != nil {
		return nil, fmt.Errorf("leyendo la CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("ca.crt no tiene ningun certificado valido")
	}

	return &http.Transport{
		TLSClientConfig: &tls.Config{
			Certificates: []tls.Certificate{cert},
			RootCAs:      pool,
			// se conecta a la IP del pod y no al nombre
			// por eso hay que decirle que nombre debe traer el certificado del backend
			ServerName: serverName,
			MinVersion: tls.VersionTLS13,
		},
		MaxIdleConnsPerHost: 10,
		IdleConnTimeout:     90 * time.Second,
	}, nil
}
