package k8s

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestNewClientFromKubeconfigClientCert covers the operator kubeconfig shape
// that lives in .env: a CA + a client cert/key pair, no exec plugin. It is
// the path the existing in-cluster CLI users were already on and must keep
// working.
func TestNewClientFromKubeconfigClientCert(t *testing.T) {
	dir := t.TempDir()
	caPEM, certPEM, keyPEM := genSelfSignedCert(t)
	kubeconfig := writeKubeconfig(t, dir, "client-cert.yaml", `apiVersion: v1
kind: Config
clusters:
- name: test
  cluster:
    server: https://example.invalid:6443
    certificate-authority-data: `+base64.StdEncoding.EncodeToString(caPEM)+`
contexts:
- name: test
  context:
    cluster: test
    user: test
    namespace: agentloop
current-context: test
users:
- name: test
  user:
    client-certificate-data: `+base64.StdEncoding.EncodeToString(certPEM)+`
    client-key-data: `+base64.StdEncoding.EncodeToString(keyPEM)+`
`)

	c, err := NewClientFromKubeconfig(kubeconfig, "")
	if err != nil {
		t.Fatalf("NewClientFromKubeconfig: %v", err)
	}
	if c.BaseURL != "https://example.invalid:6443" {
		t.Errorf("BaseURL = %q, want https://example.invalid:6443", c.BaseURL)
	}
	if c.Namespace != "agentloop" {
		t.Errorf("Namespace = %q, want agentloop", c.Namespace)
	}
	if c.Token != "" {
		t.Errorf("Token = %q, want empty (auth lives on the transport)", c.Token)
	}
	if c.HTTPClient == nil || c.HTTPClient.Transport == nil {
		t.Fatal("HTTPClient.Transport must be set so the rest.Config-derived auth runs")
	}
}

// TestNewClientFromKubeconfigBearerToken covers a static-token kubeconfig.
// It is the simplest shape (and the one the old hand-rolled loader handled),
// so we just verify the loader still wires it correctly.
func TestNewClientFromKubeconfigBearerToken(t *testing.T) {
	dir := t.TempDir()
	caPEM, _, _ := genSelfSignedCert(t)
	kubeconfig := writeKubeconfig(t, dir, "bearer.yaml", `apiVersion: v1
kind: Config
clusters:
- name: test
  cluster:
    server: https://api.example.invalid
    certificate-authority-data: `+base64.StdEncoding.EncodeToString(caPEM)+`
contexts:
- name: test
  context:
    cluster: test
    user: test
current-context: test
users:
- name: test
  user:
    token: sha256~deadbeefcafefeed
`)

	c, err := NewClientFromKubeconfig(kubeconfig, "")
	if err != nil {
		t.Fatalf("NewClientFromKubeconfig: %v", err)
	}
	if c.BaseURL != "https://api.example.invalid" {
		t.Errorf("BaseURL = %q, want https://api.example.invalid", c.BaseURL)
	}
	// Token stays empty: the bearer token is injected by the rest.Transport so
	// the do() path skips its own Authorization header.
	if c.Token != "" {
		t.Errorf("Token = %q, want empty (token is handled by transport)", c.Token)
	}
}

// TestNewClientFromKubeconfigExecPlugin covers an EKS/GKE-style exec-plugin
// kubeconfig. The plugin binary doesn't exist here — what matters is that
// construction itself does not error, because the credential plugin is only
// invoked when a request is actually made. The hand-rolled loader could not
// satisfy this at all, which is what motivates the dependency.
func TestNewClientFromKubeconfigExecPlugin(t *testing.T) {
	dir := t.TempDir()
	caPEM, _, _ := genSelfSignedCert(t)
	kubeconfig := writeKubeconfig(t, dir, "exec.yaml", `apiVersion: v1
kind: Config
clusters:
- name: test
  cluster:
    server: https://eks.example.invalid
    certificate-authority-data: `+base64.StdEncoding.EncodeToString(caPEM)+`
contexts:
- name: test
  context:
    cluster: test
    user: test
current-context: test
users:
- name: test
  user:
    exec:
      apiVersion: client.authentication.k8s.io/v1beta1
      command: aws-iam-authenticator
      args:
      - token
      - -i
      - my-cluster
`)

	c, err := NewClientFromKubeconfig(kubeconfig, "")
	if err != nil {
		t.Fatalf("NewClientFromKubeconfig with exec plugin: %v", err)
	}
	if c.BaseURL != "https://eks.example.invalid" {
		t.Errorf("BaseURL = %q, want https://eks.example.invalid", c.BaseURL)
	}
	if c.HTTPClient == nil || c.HTTPClient.Transport == nil {
		t.Fatal("HTTPClient.Transport must be set; exec auth runs through it on first request")
	}
}

// TestNewClientFromKubeconfigContextOverride checks that a non-default
// --context selection actually changes the resolved cluster + namespace.
func TestNewClientFromKubeconfigContextOverride(t *testing.T) {
	dir := t.TempDir()
	caPEM, _, _ := genSelfSignedCert(t)
	kubeconfig := writeKubeconfig(t, dir, "multi.yaml", `apiVersion: v1
kind: Config
clusters:
- name: a
  cluster:
    server: https://a.example.invalid
    certificate-authority-data: `+base64.StdEncoding.EncodeToString(caPEM)+`
- name: b
  cluster:
    server: https://b.example.invalid
    certificate-authority-data: `+base64.StdEncoding.EncodeToString(caPEM)+`
contexts:
- name: a
  context:
    cluster: a
    user: u
    namespace: ns-a
- name: b
  context:
    cluster: b
    user: u
    namespace: ns-b
current-context: a
users:
- name: u
  user:
    token: t
`)

	c, err := NewClientFromKubeconfig(kubeconfig, "b")
	if err != nil {
		t.Fatalf("NewClientFromKubeconfig: %v", err)
	}
	if c.BaseURL != "https://b.example.invalid" {
		t.Errorf("BaseURL = %q, want https://b.example.invalid (context override)", c.BaseURL)
	}
	if c.Namespace != "ns-b" {
		t.Errorf("Namespace = %q, want ns-b", c.Namespace)
	}
}

// TestNewClientFromKubeconfigMissingFile makes sure a bad path returns the
// loader error (so callers can surface a clear message to the user) rather
// than panicking later.
func TestNewClientFromKubeconfigMissingFile(t *testing.T) {
	if _, err := NewClientFromKubeconfig(filepath.Join(t.TempDir(), "nope.yaml"), ""); err == nil {
		t.Fatal("expected an error for a missing kubeconfig path, got nil")
	}
}

// writeKubeconfig writes a kubeconfig YAML into dir and returns its absolute
// path.
func writeKubeconfig(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}
	return path
}

// genSelfSignedCert returns a CA-grade self-signed cert plus a leaf
// cert/key pair, all PEM-encoded. The values are throwaway: we only need
// shapes the kubeconfig loader will accept as valid PEM, not a working TLS
// handshake.
func genSelfSignedCert(t *testing.T) (caPEM, certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "agentloop-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	derCA, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derCA})
	certPEM = caPEM // for simplicity reuse the CA cert as the client cert
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	// strings.HasPrefix sanity check so a future change doesn't silently make
	// the PEM blocks empty.
	if !strings.HasPrefix(string(caPEM), "-----BEGIN CERTIFICATE-----") {
		t.Fatal("generated CA PEM missing header")
	}
	return caPEM, certPEM, keyPEM
}
