package k8s

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	ErrAlreadyExists = errors.New("kubernetes resource already exists")
	ErrConflict      = errors.New("kubernetes resource conflict")
	ErrNotFound      = errors.New("kubernetes resource not found")
	ErrForbidden     = errors.New("kubernetes request forbidden")
	ErrUnauthorized  = errors.New("kubernetes request unauthorized")
	ErrGone          = errors.New("kubernetes resource version expired")
)

type fileSig struct {
	modTime int64
	size    int64
	ok      bool
}

func statSig(path string) fileSig {
	if path == "" {
		return fileSig{}
	}
	fi, err := os.Stat(path)
	if err != nil {
		return fileSig{}
	}
	return fileSig{modTime: fi.ModTime().UnixNano(), size: fi.Size(), ok: true}
}

type credSnapshot struct {
	baseURL  string
	token    string
	caPEM    []byte
	caHash   [32]byte
	cert     *tls.Certificate
	certHash [32]byte

	// File paths tracked for mtime-based hot reload.
	kubeconfigPath string
	caFile         string
	certFile       string
	keyFile        string
	tokenFile      string

	// Last observed signatures for fast change detection.
	kcSig    fileSig
	caSig    fileSig
	certSig  fileSig
	keySig   fileSig
	tokenSig fileSig
}

// Client is a lightweight stdlib Kubernetes REST & Watch client with dynamic TLS
// client certificate, CA, and Bearer token hot-reloading (keeps static agent binary < 9 MB).
type Client struct {
	source    string
	inCluster bool
	kcPath    string
	reloadMin time.Duration // minimum interval between stat checks (bypassed by ForceReload)

	mu            sync.RWMutex
	snap          *credSnapshot
	lastStatCheck time.Time
	transport     *http.Transport
	httpClient    *http.Client
	watchHTTP     *http.Client

	credReloads atomic.Uint64
}

// Source describes which kubeconfig path or in-cluster SA authenticated this client.
func (c *Client) Source() string {
	return c.source
}

// CredReloadCount returns how many times credentials (cert/token/CA) were reloaded after initial load.
func (c *Client) CredReloadCount() uint64 {
	return c.credReloads.Load()
}

// NewClient creates a Kubernetes client from kubeconfigSpec (a single path or comma-separated
// candidate paths in priority order) or in-cluster SA config if kubeconfigSpec is empty.
func NewClient(kubeconfigSpec string) (*Client, error) {
	if strings.TrimSpace(kubeconfigSpec) != "" {
		var errs []string
		for _, rawPath := range strings.Split(kubeconfigSpec, ",") {
			p := strings.TrimSpace(rawPath)
			if p == "" {
				continue
			}
			c, err := newFromKubeconfig(p)
			if err == nil {
				return c, nil
			}
			errs = append(errs, fmt.Sprintf("%s: %v", p, err))
		}
		return nil, fmt.Errorf("no usable kubeconfig (%s)", strings.Join(errs, "; "))
	}
	if _, err := os.Stat("/var/run/secrets/kubernetes.io/serviceaccount/token"); err == nil {
		return newInCluster()
	}
	return nil, fmt.Errorf("no kubeconfig provided and not running in-cluster")
}

func newInCluster() (*Client, error) {
	snap, err := loadInClusterSnapshot()
	if err != nil {
		return nil, err
	}
	c := &Client{
		source:    "in-cluster-sa",
		inCluster: true,
		reloadMin: time.Second,
	}
	if err := c.applySnapshot(snap, false); err != nil {
		return nil, err
	}
	return c, nil
}

func loadInClusterSnapshot() (*credSnapshot, error) {
	host := os.Getenv("KUBERNETES_SERVICE_HOST")
	port := os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, fmt.Errorf("KUBERNETES_SERVICE_HOST/PORT not set")
	}
	tokenFile := "/var/run/secrets/kubernetes.io/serviceaccount/token"
	caFile := "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	tokenBytes, err := os.ReadFile(tokenFile)
	if err != nil {
		return nil, fmt.Errorf("read SA token: %w", err)
	}
	caBytes, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("read SA ca.crt: %w", err)
	}
	return &credSnapshot{
		baseURL:   "https://" + host + ":" + port,
		token:     strings.TrimSpace(string(tokenBytes)),
		caPEM:     caBytes,
		caHash:    sha256.Sum256(caBytes),
		caFile:    caFile,
		tokenFile: tokenFile,
		caSig:     statSig(caFile),
		tokenSig:  statSig(tokenFile),
	}, nil
}

func newFromKubeconfig(path string) (*Client, error) {
	snap, err := loadKubeconfigSnapshot(path)
	if err != nil {
		return nil, err
	}
	c := &Client{
		source:    path,
		kcPath:    path,
		reloadMin: time.Second,
	}
	if err := c.applySnapshot(snap, false); err != nil {
		return nil, err
	}
	return c, nil
}

func resolveKubeconfigRelPath(kcPath, p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(filepath.Dir(kcPath), p)
}

func loadKubeconfigSnapshot(path string) (*credSnapshot, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read kubeconfig %s: %w", path, err)
	}
	var (
		server    string
		token     string
		tokenFile string
		caFile    string
		certFile  string
		keyFile   string
		caData    []byte
		certData  []byte
		keyData   []byte
	)

	sc := bufio.NewScanner(bytes.NewReader(raw))
	// Allow long base64 lines in kubeconfigs.
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(strings.Trim(v, `"'`))
		switch k {
		case "server":
			if server == "" && v != "" {
				server = strings.TrimRight(v, "/")
			}
		case "token":
			if token == "" && v != "" {
				token = v
			}
		case "tokenFile":
			if token == "" && v != "" {
				tokenFile = resolveKubeconfigRelPath(path, v)
				b, rerr := os.ReadFile(tokenFile)
				if rerr != nil {
					return nil, fmt.Errorf("read tokenFile %s: %w", tokenFile, rerr)
				}
				token = strings.TrimSpace(string(b))
			}
		case "certificate-authority-data":
			if len(caData) == 0 && v != "" {
				b, derr := base64.StdEncoding.DecodeString(v)
				if derr != nil {
					return nil, fmt.Errorf("decode certificate-authority-data: %w", derr)
				}
				caData = b
			}
		case "certificate-authority":
			if len(caData) == 0 && v != "" {
				caFile = resolveKubeconfigRelPath(path, v)
				b, rerr := os.ReadFile(caFile)
				if rerr != nil {
					return nil, fmt.Errorf("read certificate-authority %s: %w", caFile, rerr)
				}
				caData = b
			}
		case "client-certificate-data":
			if len(certData) == 0 && v != "" {
				b, derr := base64.StdEncoding.DecodeString(v)
				if derr != nil {
					return nil, fmt.Errorf("decode client-certificate-data: %w", derr)
				}
				certData = b
			}
		case "client-certificate":
			if len(certData) == 0 && v != "" {
				certFile = resolveKubeconfigRelPath(path, v)
				b, rerr := os.ReadFile(certFile)
				if rerr != nil {
					return nil, fmt.Errorf("read client-certificate %s: %w", certFile, rerr)
				}
				certData = b
			}
		case "client-key-data":
			if len(keyData) == 0 && v != "" {
				b, derr := base64.StdEncoding.DecodeString(v)
				if derr != nil {
					return nil, fmt.Errorf("decode client-key-data: %w", derr)
				}
				keyData = b
			}
		case "client-key":
			if len(keyData) == 0 && v != "" {
				keyFile = resolveKubeconfigRelPath(path, v)
				b, rerr := os.ReadFile(keyFile)
				if rerr != nil {
					return nil, fmt.Errorf("read client-key %s: %w", keyFile, rerr)
				}
				keyData = b
			}
		}
	}

	if server == "" {
		return nil, fmt.Errorf("kubeconfig %s missing server URL", path)
	}
	if token == "" && (len(certData) == 0 || len(keyData) == 0) {
		return nil, fmt.Errorf("kubeconfig %s missing usable credentials", path)
	}

	snap := &credSnapshot{
		baseURL:        strings.TrimRight(server, "/"),
		token:          token,
		caPEM:          caData,
		caHash:         sha256.Sum256(caData),
		kubeconfigPath: path,
		caFile:         caFile,
		certFile:       certFile,
		keyFile:        keyFile,
		tokenFile:      tokenFile,
		kcSig:          statSig(path),
		caSig:          statSig(caFile),
		certSig:        statSig(certFile),
		keySig:         statSig(keyFile),
		tokenSig:       statSig(tokenFile),
	}

	if len(certData) > 0 && len(keyData) > 0 {
		cert, err := tls.X509KeyPair(certData, keyData)
		if err != nil {
			return nil, fmt.Errorf("load client cert/key: %w", err)
		}
		snap.cert = &cert
		h := sha256.New()
		h.Write(certData)
		h.Write(keyData)
		copy(snap.certHash[:], h.Sum(nil))
	}

	return snap, nil
}

func (c *Client) applySnapshot(snap *credSnapshot, isReload bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	oldSnap := c.snap
	needNewTransport := c.transport == nil ||
		oldSnap == nil ||
		oldSnap.caHash != snap.caHash ||
		oldSnap.certHash != snap.certHash

	if needNewTransport {
		tlsCfg := &tls.Config{
			MinVersion: tls.VersionTLS12,
			GetClientCertificate: func(_ *tls.CertificateRequestInfo) (*tls.Certificate, error) {
				return c.getClientCertificate()
			},
		}
		if len(snap.caPEM) > 0 {
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(snap.caPEM) {
				return fmt.Errorf("failed to parse CA PEM")
			}
			tlsCfg.RootCAs = pool
		}
		tr := &http.Transport{
			TLSClientConfig:   tlsCfg,
			ForceAttemptHTTP2: true,
		}
		oldTr := c.transport
		c.transport = tr
		c.httpClient = &http.Client{
			Transport: tr,
			Timeout:   15 * time.Second,
		}
		c.watchHTTP = &http.Client{
			Transport: tr,
			Timeout:   0,
		}
		if oldTr != nil {
			oldTr.CloseIdleConnections()
		}
	} else if oldSnap != nil && oldSnap.certHash != snap.certHash && c.transport != nil {
		// Client cert rotated on disk: close idle keep-alive connections so subsequent
		// requests perform a fresh TLS handshake presenting the new client certificate.
		c.transport.CloseIdleConnections()
	}

	changed := oldSnap == nil ||
		oldSnap.token != snap.token ||
		oldSnap.certHash != snap.certHash ||
		oldSnap.caHash != snap.caHash ||
		oldSnap.baseURL != snap.baseURL

	c.snap = snap
	c.lastStatCheck = time.Now()
	if isReload && changed {
		c.credReloads.Add(1)
	}
	return nil
}

func (c *Client) getClientCertificate() (*tls.Certificate, error) {
	_ = c.maybeReload(false)
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.snap == nil || c.snap.cert == nil {
		return &tls.Certificate{}, nil
	}
	return c.snap.cert, nil
}

func (s *credSnapshot) filesChanged() bool {
	if s.kubeconfigPath != "" && statSig(s.kubeconfigPath) != s.kcSig {
		return true
	}
	if s.caFile != "" && statSig(s.caFile) != s.caSig {
		return true
	}
	if s.certFile != "" && statSig(s.certFile) != s.certSig {
		return true
	}
	if s.keyFile != "" && statSig(s.keyFile) != s.keySig {
		return true
	}
	if s.tokenFile != "" && statSig(s.tokenFile) != s.tokenSig {
		return true
	}
	return false
}

// maybeReload checks file mtimes/sizes and hot-reloads credentials if anything changed on disk.
func (c *Client) maybeReload(force bool) error {
	c.mu.RLock()
	snap := c.snap
	lastCheck := c.lastStatCheck
	reloadMin := c.reloadMin
	inCluster := c.inCluster
	kcPath := c.kcPath
	c.mu.RUnlock()

	if snap == nil {
		return nil
	}
	if !force {
		if time.Since(lastCheck) < reloadMin {
			return nil
		}
		if !snap.filesChanged() {
			c.mu.Lock()
			c.lastStatCheck = time.Now()
			c.mu.Unlock()
			return nil
		}
	}

	var (
		newSnap *credSnapshot
		err     error
	)
	if inCluster {
		newSnap, err = loadInClusterSnapshot()
	} else {
		newSnap, err = loadKubeconfigSnapshot(kcPath)
	}
	if err != nil {
		return err
	}
	if err := c.applySnapshot(newSnap, true); err != nil {
		return err
	}
	if force {
		// Force idle connection teardown so mTLS connections renegotiate with rotated cert.
		c.mu.RLock()
		tr := c.transport
		c.mu.RUnlock()
		if tr != nil {
			tr.CloseIdleConnections()
		}
	}
	return nil
}

// ForceReload immediately re-reads credentials (kubeconfig, cert/key, token, CA) from disk
// and drops idle HTTP connections so the next request negotiates fresh TLS credentials.
func (c *Client) ForceReload() error {
	return c.maybeReload(true)
}

func (c *Client) snapshotForRequest() (baseURL, token string, httpCli, watchCli *http.Client) {
	_ = c.maybeReload(false)
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.snap.baseURL, c.snap.token, c.httpClient, c.watchHTTP
}

func (c *Client) doJSON(ctx context.Context, method, path, contentType string, body interface{}, out interface{}) error {
	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}

	for attempt := 0; attempt < 2; attempt++ {
		baseURL, token, httpCli, _ := c.snapshotForRequest()
		var bodyReader io.Reader
		if bodyBytes != nil {
			bodyReader = bytes.NewReader(bodyBytes)
		}
		req, err := http.NewRequestWithContext(ctx, method, baseURL+path, bodyReader)
		if err != nil {
			return err
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		req.Header.Set("Accept", "application/json")

		resp, err := httpCli.Do(req)
		if err != nil {
			// TLS handshake failures after cert rotation can surface as client errors;
			// try one force-reload before returning the error.
			if attempt == 0 && ctx.Err() == nil {
				if rerr := c.ForceReload(); rerr == nil {
					continue
				}
			}
			return err
		}

		respBody, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			return readErr
		}

		if resp.StatusCode == http.StatusUnauthorized {
			if attempt == 0 {
				_ = c.ForceReload()
				continue
			}
			return fmt.Errorf("%w: k8s %s %s: %s", ErrUnauthorized, method, path, strings.TrimSpace(string(respBody)))
		}
		if resp.StatusCode == http.StatusConflict {
			if method == http.MethodPost {
				return fmt.Errorf("%w: %s", ErrAlreadyExists, strings.TrimSpace(string(respBody)))
			}
			return fmt.Errorf("%w: %s", ErrConflict, strings.TrimSpace(string(respBody)))
		}
		if resp.StatusCode == http.StatusNotFound {
			return fmt.Errorf("%w: %s", ErrNotFound, strings.TrimSpace(string(respBody)))
		}
		if resp.StatusCode == http.StatusForbidden {
			return fmt.Errorf("%w: %s", ErrForbidden, strings.TrimSpace(string(respBody)))
		}
		if resp.StatusCode == http.StatusGone {
			return fmt.Errorf("%w: %s", ErrGone, strings.TrimSpace(string(respBody)))
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("k8s %s %s failed (%d): %s", method, path, resp.StatusCode, strings.TrimSpace(string(respBody)))
		}
		if out != nil && len(respBody) > 0 {
			if err := json.Unmarshal(respBody, out); err != nil {
				return fmt.Errorf("decode %s %s: %w", method, path, err)
			}
		}
		return nil
	}
	return fmt.Errorf("k8s %s %s exhausted retries", method, path)
}

func (c *Client) watchStream(ctx context.Context, path, resourceVersion string, onRawEvent func(evType string, obj json.RawMessage)) error {
	for attempt := 0; attempt < 2; attempt++ {
		baseURL, token, _, watchCli := c.snapshotForRequest()
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		url := fmt.Sprintf("%s%s%swatch=true&timeoutSeconds=300", baseURL, path, sep)
		if resourceVersion != "" {
			url += "&resourceVersion=" + resourceVersion
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Set("Accept", "application/json")

		resp, err := watchCli.Do(req)
		if err != nil {
			if attempt == 0 && ctx.Err() == nil {
				if rerr := c.ForceReload(); rerr == nil {
					continue
				}
			}
			return err
		}

		if resp.StatusCode == http.StatusUnauthorized {
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if attempt == 0 {
				_ = c.ForceReload()
				continue
			}
			return fmt.Errorf("%w: watch %s: %s", ErrUnauthorized, path, strings.TrimSpace(string(b)))
		}
		if resp.StatusCode == http.StatusGone {
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			return fmt.Errorf("%w: watch %s: %s", ErrGone, path, strings.TrimSpace(string(b)))
		}
		if resp.StatusCode == http.StatusForbidden {
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			return fmt.Errorf("%w: watch %s (403): %s", ErrForbidden, path, strings.TrimSpace(string(b)))
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			return fmt.Errorf("watch %s failed (%d): %s", path, resp.StatusCode, strings.TrimSpace(string(b)))
		}

		defer resp.Body.Close()
		dec := json.NewDecoder(resp.Body)
		for {
			var ev WatchEvent
			if err := dec.Decode(&ev); err != nil {
				if errors.Is(err, io.EOF) || ctx.Err() != nil {
					return nil
				}
				return err
			}
			if ev.Type == "ERROR" {
				return parseWatchError(ev.Object)
			}
			onRawEvent(ev.Type, ev.Object)
		}
	}
	return nil
}

// --- Nodes ---

func (c *Client) GetNode(ctx context.Context, name string) (*Node, error) {
	var n Node
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/nodes/"+name, "", nil, &n); err != nil {
		return nil, err
	}
	return &n, nil
}

func (c *Client) ListNodes(ctx context.Context) (*NodeList, error) {
	var nl NodeList
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/nodes", "", nil, &nl); err != nil {
		return nil, err
	}
	return &nl, nil
}

func (c *Client) PatchNodeAnnotations(ctx context.Context, name string, annotations map[string]string) error {
	patch := map[string]interface{}{
		"metadata": map[string]interface{}{
			"annotations": annotations,
		},
	}
	return c.doJSON(ctx, http.MethodPatch, "/api/v1/nodes/"+name, "application/merge-patch+json", patch, nil)
}

func (c *Client) WatchNodes(ctx context.Context, resourceVersion string, onEvent func(eventType string, node *Node)) error {
	return c.watchStream(ctx, "/api/v1/nodes", resourceVersion, func(evType string, raw json.RawMessage) {
		var node Node
		if err := json.Unmarshal(raw, &node); err != nil {
			return
		}
		onEvent(evType, &node)
	})
}

// --- ConfigMaps ---

func (c *Client) GetConfigMap(ctx context.Context, namespace, name string) (*ConfigMap, error) {
	var cm ConfigMap
	path := fmt.Sprintf("/api/v1/namespaces/%s/configmaps/%s", namespace, name)
	if err := c.doJSON(ctx, http.MethodGet, path, "", nil, &cm); err != nil {
		return nil, err
	}
	return &cm, nil
}

func (c *Client) CreateConfigMap(ctx context.Context, namespace string, cm *ConfigMap) (*ConfigMap, error) {
	cm.APIVersion = "v1"
	cm.Kind = "ConfigMap"
	var out ConfigMap
	path := fmt.Sprintf("/api/v1/namespaces/%s/configmaps", namespace)
	if err := c.doJSON(ctx, http.MethodPost, path, "application/json", cm, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) UpdateConfigMap(ctx context.Context, namespace string, cm *ConfigMap) (*ConfigMap, error) {
	cm.APIVersion = "v1"
	cm.Kind = "ConfigMap"
	var out ConfigMap
	path := fmt.Sprintf("/api/v1/namespaces/%s/configmaps/%s", namespace, cm.Metadata.Name)
	if err := c.doJSON(ctx, http.MethodPut, path, "application/json", cm, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// --- Leases ---

func (c *Client) ListLeases(ctx context.Context, namespace string) (*LeaseList, error) {
	var ll LeaseList
	path := fmt.Sprintf("/apis/coordination.k8s.io/v1/namespaces/%s/leases", namespace)
	if err := c.doJSON(ctx, http.MethodGet, path, "", nil, &ll); err != nil {
		return nil, err
	}
	return &ll, nil
}

func (c *Client) CreateLease(ctx context.Context, namespace string, lease *Lease) (*Lease, error) {
	lease.APIVersion = "coordination.k8s.io/v1"
	lease.Kind = "Lease"
	var out Lease
	path := fmt.Sprintf("/apis/coordination.k8s.io/v1/namespaces/%s/leases", namespace)
	if err := c.doJSON(ctx, http.MethodPost, path, "application/json", lease, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) PatchLeaseAnnotations(ctx context.Context, namespace, name string, holderIdentity string, annotations map[string]string) error {
	patch := map[string]interface{}{
		"metadata": map[string]interface{}{
			"annotations": annotations,
		},
	}
	if holderIdentity != "" {
		patch["spec"] = map[string]interface{}{
			"holderIdentity": holderIdentity,
		}
	}
	path := fmt.Sprintf("/apis/coordination.k8s.io/v1/namespaces/%s/leases/%s", namespace, name)
	return c.doJSON(ctx, http.MethodPatch, path, "application/merge-patch+json", patch, nil)
}

func (c *Client) WatchLeases(ctx context.Context, namespace, resourceVersion string, onEvent func(eventType string, lease *Lease)) error {
	path := fmt.Sprintf("/apis/coordination.k8s.io/v1/namespaces/%s/leases", namespace)
	return c.watchStream(ctx, path, resourceVersion, func(evType string, raw json.RawMessage) {
		var lease Lease
		if err := json.Unmarshal(raw, &lease); err != nil {
			return
		}
		onEvent(evType, &lease)
	})
}

// --- Pods ---

func (c *Client) ListPods(ctx context.Context) (*PodList, error) {
	var pl PodList
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/pods", "", nil, &pl); err != nil {
		return nil, err
	}
	return &pl, nil
}

func (c *Client) WatchPods(ctx context.Context, resourceVersion string, onEvent func(eventType string, pod *Pod)) error {
	return c.watchStream(ctx, "/api/v1/pods", resourceVersion, func(evType string, raw json.RawMessage) {
		var pod Pod
		if err := json.Unmarshal(raw, &pod); err != nil {
			return
		}
		onEvent(evType, &pod)
	})
}

// --- Namespaces ---

func (c *Client) ListNamespaces(ctx context.Context) (*NamespaceList, error) {
	var nl NamespaceList
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/namespaces", "", nil, &nl); err != nil {
		return nil, err
	}
	return &nl, nil
}

func (c *Client) WatchNamespaces(ctx context.Context, resourceVersion string, onEvent func(eventType string, ns *Namespace)) error {
	return c.watchStream(ctx, "/api/v1/namespaces", resourceVersion, func(evType string, raw json.RawMessage) {
		var ns Namespace
		if err := json.Unmarshal(raw, &ns); err != nil {
			return
		}
		onEvent(evType, &ns)
	})
}

// --- NetworkPolicies ---

func (c *Client) ListNetworkPolicies(ctx context.Context) (*NetworkPolicyList, error) {
	var npl NetworkPolicyList
	if err := c.doJSON(ctx, http.MethodGet, "/apis/networking.k8s.io/v1/networkpolicies", "", nil, &npl); err != nil {
		return nil, err
	}
	return &npl, nil
}

func (c *Client) WatchNetworkPolicies(ctx context.Context, resourceVersion string, onEvent func(eventType string, np *NetworkPolicy)) error {
	return c.watchStream(ctx, "/apis/networking.k8s.io/v1/networkpolicies", resourceVersion, func(evType string, raw json.RawMessage) {
		var np NetworkPolicy
		if err := json.Unmarshal(raw, &np); err != nil {
			return
		}
		onEvent(evType, &np)
	})
}
