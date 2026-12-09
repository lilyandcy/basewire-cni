package k8s

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func generateSelfSignedCombinedPEM(t *testing.T, serial int64, cn string) []byte {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	var out []byte
	out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	out = append(out, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})...)
	return out
}

func generateServerCAAndCert(t *testing.T) (caPEM []byte, serverCert tls.Certificate) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(100),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(101),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caTmpl, &srvKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	srvKeyDER, err := x509.MarshalECPrivateKey(srvKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvDER}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: srvKeyDER}),
	)
	if err != nil {
		t.Fatal(err)
	}
	return caPEM, cert
}

func TestNewClientMultiPathFallbackAndCombinedPEM(t *testing.T) {
	dir := t.TempDir()
	missingPath := filepath.Join(dir, "missing-kubeconfig")
	kubeletKC := filepath.Join(dir, "kubelet-kubeconfig")
	pemPath := filepath.Join(dir, "kubelet-client-current.pem")

	kcYAML := "apiVersion: v1\nclusters:\n- cluster:\n    server: https://127.0.0.1:6443\n  name: aks\nusers:\n- name: kubelet\n  user:\n    client-certificate: " + pemPath + "\n    client-key: " + pemPath + "\n"
	if err := os.WriteFile(kubeletKC, []byte(kcYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	// Before kubelet writes its client cert PEM, NewClient must fail so the boot loop retries.
	if _, err := NewClient(missingPath + "," + kubeletKC); err == nil {
		t.Fatalf("expected error while client-certificate PEM does not exist yet")
	}

	// Once kubelet writes the combined cert+key PEM, fallback picks kubeletKC cleanly.
	if err := os.WriteFile(pemPath, generateSelfSignedCombinedPEM(t, 1, "system:node:test-node"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := NewClient(missingPath + "," + kubeletKC)
	if err != nil {
		t.Fatalf("expected kubelet kubeconfig fallback to succeed, got: %v", err)
	}
	if c.Source() != kubeletKC {
		t.Fatalf("expected source %s, got %s", kubeletKC, c.Source())
	}
}

func TestClientHotReloadsRotatedClientCertAndRetries401(t *testing.T) {
	dir := t.TempDir()
	caPEM, srvCert := generateServerCAAndCert(t)
	caPath := filepath.Join(dir, "ca.crt")
	pemPath := filepath.Join(dir, "kubelet-client-current.pem")
	kcPath := filepath.Join(dir, "kubelet-kubeconfig")

	if err := os.WriteFile(caPath, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pemPath, generateSelfSignedCombinedPEM(t, 1, "system:node:n1"), 0o600); err != nil {
		t.Fatal(err)
	}

	var acceptedSerial atomic.Int64
	acceptedSerial.Store(1)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			http.Error(w, "no client cert", http.StatusUnauthorized)
			return
		}
		got := r.TLS.PeerCertificates[0].SerialNumber.Int64()
		if got != acceptedSerial.Load() {
			// Force connection close so retry opens a fresh TLS handshake.
			w.Header().Set("Connection", "close")
			http.Error(w, "expired client cert", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(Node{Metadata: ObjectMeta{Name: "n1"}})
	}))
	srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{srvCert},
		ClientAuth:   tls.RequireAnyClientCert,
	}
	srv.StartTLS()
	defer srv.Close()

	kcYAML := "apiVersion: v1\nclusters:\n- cluster:\n    server: " + srv.URL + "\n    certificate-authority: " + caPath + "\n  name: aks\nusers:\n- name: kubelet\n  user:\n    client-certificate: " + pemPath + "\n    client-key: " + pemPath + "\n"
	if err := os.WriteFile(kcPath, []byte(kcYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	cli, err := NewClient(kcPath)
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	// Keep reloadMin long so we prove 401 triggers immediate ForceReload without waiting.
	cli.reloadMin = time.Hour

	ctx := context.Background()
	n, err := cli.GetNode(ctx, "n1")
	if err != nil || n.Metadata.Name != "n1" {
		t.Fatalf("initial GetNode with serial 1 failed: (%+v, %v)", n, err)
	}

	// Rotate client certificate on disk to serial 2 and require serial 2 on server.
	if err := os.WriteFile(pemPath, generateSelfSignedCombinedPEM(t, 2, "system:node:n1"), 0o600); err != nil {
		t.Fatal(err)
	}
	acceptedSerial.Store(2)

	// Client hits 401 with cached serial 1 -> ForceReloads serial 2 -> retries -> succeeds!
	n, err = cli.GetNode(ctx, "n1")
	if err != nil || n.Metadata.Name != "n1" {
		t.Fatalf("GetNode after cert rotation failed: (%+v, %v)", n, err)
	}
	if cli.CredReloadCount() < 1 {
		t.Fatalf("expected CredReloadCount >= 1 after rotation, got %d", cli.CredReloadCount())
	}
}

func TestClientHotReloadsRotatedTokenFileOn401(t *testing.T) {
	dir := t.TempDir()
	caPEM, srvCert := generateServerCAAndCert(t)
	caPath := filepath.Join(dir, "ca.crt")
	tokPath := filepath.Join(dir, "token")
	kcPath := filepath.Join(dir, "kubeconfig")

	if err := os.WriteFile(caPath, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokPath, []byte("token-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	expectedToken := "token-v1"

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		want := "Bearer " + expectedToken
		mu.Unlock()
		if r.Header.Get("Authorization") != want {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(NodeList{Metadata: ListMeta{ResourceVersion: "10"}})
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{srvCert}}
	srv.StartTLS()
	defer srv.Close()

	kcYAML := "apiVersion: v1\nclusters:\n- cluster:\n    server: " + srv.URL + "\n    certificate-authority: " + caPath + "\n  name: aks\nusers:\n- name: agent\n  user:\n    tokenFile: " + tokPath + "\n"
	if err := os.WriteFile(kcPath, []byte(kcYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	cli, err := NewClient(kcPath)
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	cli.reloadMin = time.Hour

	if _, err := cli.ListNodes(context.Background()); err != nil {
		t.Fatalf("initial ListNodes failed: %v", err)
	}

	// Rotate token on disk and require token-v2 on server.
	if err := os.WriteFile(tokPath, []byte("token-v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	expectedToken = "token-v2"
	mu.Unlock()

	if _, err := cli.ListNodes(context.Background()); err != nil {
		t.Fatalf("ListNodes after token rotation failed: %v", err)
	}
	if cli.CredReloadCount() != 1 {
		t.Fatalf("expected CredReloadCount == 1, got %d", cli.CredReloadCount())
	}
}

func TestReflectorIncrementalWatchAnd410GoneRelist(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var listCalls atomic.Int32
	var watchCalls atomic.Int32
	var reconnects atomic.Int32

	var mu sync.Mutex
	seenEvents := []string{}
	replacedSets := [][]string{}

	doneCh := make(chan struct{})

	ref := &Reflector[Node]{
		Name:           "nodes-test",
		ResyncMin:      time.Hour,
		ResyncMax:      time.Hour,
		InitialBackoff: 10 * time.Millisecond,
		MaxBackoff:     50 * time.Millisecond,
		GetRV:          func(n Node) string { return n.Metadata.ResourceVersion },
		OnReconnect:    func() { reconnects.Add(1) },
		List: func(ctx context.Context) ([]Node, string, error) {
			c := listCalls.Add(1)
			if c == 1 {
				return []Node{{Metadata: ObjectMeta{Name: "node-a", ResourceVersion: "10"}}}, "10", nil
			}
			return []Node{
				{Metadata: ObjectMeta{Name: "node-a", ResourceVersion: "20"}},
				{Metadata: ObjectMeta{Name: "node-c", ResourceVersion: "20"}},
			}, "20", nil
		},
		Watch: func(ctx context.Context, rv string, onEvent func(string, Node)) error {
			w := watchCalls.Add(1)
			switch w {
			case 1:
				if rv != "10" {
					t.Errorf("watch 1 expected rv=10, got %s", rv)
				}
				onEvent("ADDED", Node{Metadata: ObjectMeta{Name: "node-b", ResourceVersion: "11"}})
				onEvent("DELETED", Node{Metadata: ObjectMeta{Name: "node-b", ResourceVersion: "12"}})
				return ErrGone // simulate 410 Gone
			case 2:
				if rv != "20" {
					t.Errorf("watch 2 after 410 Gone expected relisted rv=20, got %s", rv)
				}
				onEvent("MODIFIED", Node{Metadata: ObjectMeta{Name: "node-c", ResourceVersion: "21"}})
				close(doneCh)
				<-ctx.Done()
				return nil
			default:
				<-ctx.Done()
				return nil
			}
		},
		OnReplace: func(items []Node) {
			mu.Lock()
			defer mu.Unlock()
			var names []string
			for _, it := range items {
				names = append(names, it.Metadata.Name)
			}
			replacedSets = append(replacedSets, names)
		},
		OnEvent: func(evType string, n Node) {
			mu.Lock()
			defer mu.Unlock()
			seenEvents = append(seenEvents, evType+":"+n.Metadata.Name)
		},
	}

	if err := ref.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce failed: %v", err)
	}

	errCh := make(chan error, 1)
	go func() { errCh <- ref.Run(ctx) }()

	select {
	case <-doneCh:
		cancel()
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatalf("timed out waiting for 410 Gone relist recovery")
	}

	if err := <-errCh; err != nil {
		t.Fatalf("Reflector.Run returned unexpected error: %v", err)
	}

	if listCalls.Load() != 2 {
		t.Fatalf("expected 2 List calls (initial + 410 relist), got %d", listCalls.Load())
	}
	if reconnects.Load() < 1 {
		t.Fatalf("expected reconnect counter >= 1, got %d", reconnects.Load())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(replacedSets) != 2 || len(seenEvents) != 3 {
		t.Fatalf("unexpected sets=%v events=%v", replacedSets, seenEvents)
	}
}
