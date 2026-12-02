package mtls

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// la PKI se arma en memoria y los tests prueban el codigo REAL de ServerConfig y RequireCN
// no hace falta docker ni openssl

type ca struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newCA(t *testing.T, cn string) ca {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-5 * time.Minute),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return ca{cert, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// emite un certificado hoja firmado por la CA
// eku y fechas se pasan pa poder armar los casos malos
func (c ca) issue(t *testing.T, cn string, dns []string, eku x509.ExtKeyUsage, from, to time.Time) (crt, key []byte) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     dns,
		NotBefore:    from,
		NotAfter:     to,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{eku},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, &k.PublicKey, c.key)
	if err != nil {
		t.Fatal(err)
	}
	kd, _ := x509.MarshalECPrivateKey(k)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd})
}

// levanta un servidor con el codigo real, igual que lo hacen los backends
func newServer(t *testing.T, root ca) *httptest.Server {
	t.Helper()
	dir := t.TempDir()
	now := time.Now()
	crt, key := root.issue(t, "accounts", []string{"localhost"}, x509.ExtKeyUsageServerAuth, now.Add(-5*time.Minute), now.Add(time.Hour))
	os.WriteFile(filepath.Join(dir, "tls.crt"), crt, 0o600)
	os.WriteFile(filepath.Join(dir, "tls.key"), key, 0o600)
	os.WriteFile(filepath.Join(dir, "ca.crt"), root.pem, 0o600)

	cfg, err := ServerConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	srv := httptest.NewUnstartedServer(RequireCN("middleware")(ok))
	srv.TLS = cfg
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

// pega a / y regresa el codigo o el error
// withCert nil = cliente sin certificado
func get(srv *httptest.Server, root ca, withCert *tls.Certificate) (int, error) {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(root.pem)
	cfg := &tls.Config{RootCAs: pool, ServerName: "localhost", MinVersion: tls.VersionTLS13}
	if withCert != nil {
		cfg.Certificates = []tls.Certificate{*withCert}
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}, Timeout: 5 * time.Second}
	resp, err := client.Get(srv.URL)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	return resp.StatusCode, nil
}

func clientCert(t *testing.T, c ca, cn string, eku x509.ExtKeyUsage, from, to time.Time) *tls.Certificate {
	t.Helper()
	crt, key := c.issue(t, cn, nil, eku, from, to)
	pair, err := tls.X509KeyPair(crt, key)
	if err != nil {
		t.Fatal(err)
	}
	return &pair
}

func TestSinCertificadoFalla(t *testing.T) {
	root := newCA(t, "CA del proyecto")
	srv := newServer(t, root)

	// con TLS 1.3 el error sale en la primera lectura y no al conectar
	if _, err := get(srv, root, nil); err == nil {
		t.Fatal("un cliente sin certificado no deberia poder entrar")
	}
}

func TestCertificadoValidoPasa(t *testing.T) {
	root := newCA(t, "CA del proyecto")
	srv := newServer(t, root)
	now := time.Now()

	cert := clientCert(t, root, "middleware", x509.ExtKeyUsageClientAuth, now.Add(-5*time.Minute), now.Add(time.Hour))
	code, err := get(srv, root, cert)
	if err != nil || code != http.StatusOK {
		t.Fatalf("esperaba 200 y salio code=%d err=%v", code, err)
	}
}

func TestCertificadoExpiradoFalla(t *testing.T) {
	root := newCA(t, "CA del proyecto")
	srv := newServer(t, root)
	now := time.Now()

	cert := clientCert(t, root, "middleware", x509.ExtKeyUsageClientAuth, now.Add(-48*time.Hour), now.Add(-24*time.Hour))
	if _, err := get(srv, root, cert); err == nil {
		t.Fatal("un certificado expirado no deberia entrar")
	}
}

func TestOtraCAFalla(t *testing.T) {
	root := newCA(t, "CA del proyecto")
	otra := newCA(t, "CA de un atacante")
	srv := newServer(t, root)
	now := time.Now()

	// el CN es el correcto pero lo firmo otra CA
	cert := clientCert(t, otra, "middleware", x509.ExtKeyUsageClientAuth, now.Add(-5*time.Minute), now.Add(time.Hour))
	if _, err := get(srv, root, cert); err == nil {
		t.Fatal("un certificado de otra CA no deberia entrar")
	}
}

func TestEKUEquivocadoFalla(t *testing.T) {
	root := newCA(t, "CA del proyecto")
	srv := newServer(t, root)
	now := time.Now()

	// un certificado hecho pa servidor no sirve pa identificar a un cliente
	cert := clientCert(t, root, "middleware", x509.ExtKeyUsageServerAuth, now.Add(-5*time.Minute), now.Add(time.Hour))
	if _, err := get(srv, root, cert); err == nil {
		t.Fatal("un certificado con serverAuth no deberia valer como cliente")
	}
}

func TestCNNoAutorizadoRegresa403(t *testing.T) {
	root := newCA(t, "CA del proyecto")
	srv := newServer(t, root)
	now := time.Now()

	// la misma CA lo firmo pero no es el middleware
	cert := clientCert(t, root, "intruso", x509.ExtKeyUsageClientAuth, now.Add(-5*time.Minute), now.Add(time.Hour))
	code, err := get(srv, root, cert)
	if err != nil {
		t.Fatalf("el handshake deberia pasar y salio error: %v", err)
	}
	if code != http.StatusForbidden {
		t.Fatalf("esperaba 403 y salio %d", code)
	}
}
