package tls

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Certificate holds metadata about a TLS certificate managed by the Manager.
type Certificate struct {
	Domain    string    `json:"domain"`
	CertPath  string    `json:"cert_path"`
	KeyPath   string    `json:"key_path"`
	ExpiresAt time.Time `json:"expires_at"`
	AutoRenew bool      `json:"auto_renew"`
}

// Manager serves certificates from a directory and makes self-signed ones for
// names it has none for. Certificates from Let's Encrypt are the business of
// golang.org/x/crypto/acme/autocert, see cmd/proxy.
type Manager struct {
	certDir string
	email   string
	domains map[string]*Certificate
	certs   map[string]*tls.Certificate
	stamps  map[string]string           // state of the files from which certs was filled
	logged  map[string]string           // state of the files whose problem is in the log already
	stand   map[string]*tls.Certificate // self-signed, for files that cannot be used; never written to disk
	mu      sync.RWMutex
	making  sync.Mutex // held while a certificate is made

	// Allow decides for which names certificates are looked up or made; nil means
	// all names. Set it on a server that is reachable from outside.
	Allow func(domain string) bool
}

// NewManager creates a new TLS Manager. certDir is the directory where certificates
// are stored on disk, and email is the contact email for ACME registration.
func NewManager(certDir, email string) *Manager {
	return &Manager{
		certDir: certDir,
		email:   email,
		domains: make(map[string]*Certificate),
		certs:   make(map[string]*tls.Certificate),
		stamps:  make(map[string]string),
		logged:  make(map[string]string),
		stand:   make(map[string]*tls.Certificate),
	}
}

// GetCertificate is the callback used by tls.Config to select a certificate during
// the TLS handshake: the one in the directory for this name, else the one for the
// wildcard above it, else a self-signed one. Files that have changed are read
// again. Files that somebody else has put there are never written to.
func (m *Manager) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if hello == nil || hello.ServerName == "" {
		return nil, fmt.Errorf("no server name provided in TLS handshake")
	}

	domain := strings.ToLower(hello.ServerName)
	if m.Allow != nil && !m.Allow(domain) {
		return nil, fmt.Errorf("no service is published as %q", domain)
	}
	if strings.ContainsAny(domain, `/\`) || strings.Contains(domain, "..") {
		return nil, fmt.Errorf("invalid server name %q", domain)
	}

	if cert := m.find(domain); cert != nil {
		return cert, nil
	}

	// Many visitors may arrive at once: only the first makes a certificate.
	m.making.Lock()
	defer m.making.Unlock()
	if cert := m.find(domain); cert != nil {
		return cert, nil
	}
	if stamp, _ := m.stamp(domain); stamp != "" && !m.ours(domain) {
		m.mu.RLock()
		cert := m.stand[domain]
		m.mu.RUnlock()
		if cert != nil && !expired(cert) {
			return cert, nil
		}
		cert, _, _, err := newSelfSigned(domain)
		if err != nil {
			return nil, err
		}
		m.mu.Lock()
		m.stand[domain] = cert
		m.mu.Unlock()
		return cert, nil
	}
	cert, err := m.GenerateSelfSigned(domain)
	if err != nil {
		return nil, fmt.Errorf("failed to generate self-signed certificate for %s: %w", domain, err)
	}
	return cert, nil
}

// find looks for a certificate that is there already. A real one for the wildcard
// is better than one that this program has made for the name itself.
func (m *Manager) find(domain string) *tls.Certificate {
	own := m.certificate(domain)
	if own != nil && !selfMade(own) {
		return own
	}
	if _, parent, ok := strings.Cut(domain, "."); ok {
		if cert := m.certificate("*." + parent); cert != nil {
			return cert
		}
	}
	return own
}

// certificate returns the certificate for exactly this name, or nil. When its
// files cannot be used, for example because only one of them has been renewed so
// far, the one that was read before stays.
func (m *Manager) certificate(domain string) *tls.Certificate {
	stamp, _ := m.stamp(domain)
	m.mu.RLock()
	cert, seen := m.certs[domain], m.stamps[domain]
	m.mu.RUnlock()
	renew := cert != nil && selfMade(cert) && expired(cert)
	if cert != nil && !renew && (seen == stamp || stamp == "") {
		return cert
	}
	if stamp == "" {
		return nil
	}
	loaded, err := m.loadFromDisk(domain)
	if err == nil && selfMade(loaded) && expired(loaded) {
		return nil // to be replaced
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		if m.logged[domain] != stamp {
			m.logged[domain] = stamp
			log.Printf("proxy: %v", err)
		}
		return cert
	}
	if expired(loaded) {
		log.Printf("proxy: the certificate for %s has expired on %s", domain, loaded.Leaf.NotAfter.Format(time.DateOnly))
	}
	m.certs[domain], m.stamps[domain] = loaded, stamp
	return loaded
}

func (m *Manager) paths(domain string) (cert, key string) {
	dir := filepath.Join(m.certDir, sanitizeDomainForPath(domain))
	return filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
}

// stamp describes the two files of a name, so that a change can be seen. It is
// empty when there is neither.
func (m *Manager) stamp(domain string) (stamp string, complete bool) {
	if m.certDir == "" {
		return "", false
	}
	certPath, keyPath := m.paths(domain)
	complete = true
	for _, path := range []string{certPath, keyPath} {
		info, err := os.Stat(path)
		if err != nil {
			complete = false
			continue
		}
		stamp += fmt.Sprintf("%s %d %d ", filepath.Base(path), info.ModTime().UnixNano(), info.Size())
	}
	return stamp, complete
}

func expired(cert *tls.Certificate) bool {
	return cert.Leaf != nil && time.Now().After(cert.Leaf.NotAfter)
}

const organization = "NexusOps Development"

// selfMade reports whether a certificate comes from GenerateSelfSigned.
func selfMade(cert *tls.Certificate) bool {
	return cert.Leaf != nil && slices.Equal(cert.Leaf.Subject.Organization, []string{organization}) &&
		cert.Leaf.Issuer.String() == cert.Leaf.Subject.String()
}

// ours reports whether the files of a name were written by this program.
func (m *Manager) ours(domain string) bool {
	cert, err := m.loadFromDisk(domain)
	return err == nil && selfMade(cert)
}

// loadFromDisk attempts to load a certificate and key pair from the cert directory.
func (m *Manager) loadFromDisk(domain string) (*tls.Certificate, error) {
	certPath, keyPath := m.paths(domain)
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load certificate for %s: %w", domain, err)
	}
	if cert.Leaf == nil {
		if cert.Leaf, err = x509.ParseCertificate(cert.Certificate[0]); err != nil {
			return nil, fmt.Errorf("failed to load certificate for %s: %w", domain, err)
		}
	}
	return &cert, nil
}

// AddDomain registers a domain for TLS certificate management.
func (m *Manager) AddDomain(domain string) error {
	domain = strings.ToLower(strings.TrimSpace(domain))
	if domain == "" {
		return fmt.Errorf("domain cannot be empty")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if _, exists := m.domains[domain]; exists {
		return fmt.Errorf("domain %q is already registered", domain)
	}

	safeName := sanitizeDomainForPath(domain)
	m.domains[domain] = &Certificate{
		Domain:    domain,
		CertPath:  filepath.Join(m.certDir, safeName, "cert.pem"),
		KeyPath:   filepath.Join(m.certDir, safeName, "key.pem"),
		AutoRenew: true,
	}
	return nil
}

// RemoveDomain unregisters a domain and removes its cached certificate.
func (m *Manager) RemoveDomain(domain string) {
	domain = strings.ToLower(strings.TrimSpace(domain))

	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.domains, domain)
	delete(m.certs, domain)
}

// LoadCertificates loads all certificates from the cert directory into memory.
// It walks the certDir looking for cert.pem/key.pem pairs in subdirectories.
func (m *Manager) LoadCertificates() error {
	if m.certDir == "" {
		return fmt.Errorf("certificate directory not configured")
	}

	entries, err := os.ReadDir(m.certDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // No certs directory yet, not an error
		}
		return fmt.Errorf("failed to read certificate directory %s: %w", m.certDir, err)
	}

	var loadErrors []string

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		domain := strings.Replace(entry.Name(), "_wildcard", "*", 1)
		certPath, keyPath := m.paths(domain)
		stamp, complete := m.stamp(domain)
		if !complete {
			continue
		}

		cert, err := m.loadFromDisk(domain)
		if err != nil {
			loadErrors = append(loadErrors, err.Error())
			continue
		}

		m.mu.Lock()
		m.certs[domain], m.stamps[domain] = cert, stamp
		m.domains[domain] = &Certificate{
			Domain:    domain,
			CertPath:  certPath,
			KeyPath:   keyPath,
			ExpiresAt: cert.Leaf.NotAfter,
		}
		m.mu.Unlock()
	}

	if len(loadErrors) > 0 {
		return fmt.Errorf("failed to load some certificates: %s", strings.Join(loadErrors, "; "))
	}
	return nil
}

// GenerateSelfSigned creates a self-signed TLS certificate for development use.
// The certificate is valid for 365 days and is also written to disk, unless there
// are files of somebody else.
func (m *Manager) GenerateSelfSigned(domain string) (*tls.Certificate, error) {
	cert, certPEM, keyPEM, err := newSelfSigned(domain)
	if err != nil {
		return nil, err
	}
	stamp := ""
	if m.certDir != "" {
		if err := m.writeCertToDisk(domain, certPEM, keyPEM); err != nil {
			log.Printf("proxy: the self-signed certificate for %s stays in memory: %v", domain, err)
		}
		stamp, _ = m.stamp(domain)
	}

	certPath, keyPath := m.paths(domain)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.certs[domain], m.stamps[domain] = cert, stamp
	m.domains[domain] = &Certificate{
		Domain:    domain,
		CertPath:  certPath,
		KeyPath:   keyPath,
		ExpiresAt: cert.Leaf.NotAfter,
		AutoRenew: false, // Self-signed certs are not auto-renewed via ACME
	}
	return cert, nil
}

func newSelfSigned(domain string) (cert *tls.Certificate, certPEM, keyPEM []byte, err error) {
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to generate private key: %w", err)
	}

	serialNumber, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to generate serial number: %w", err)
	}

	notBefore := time.Now()
	notAfter := notBefore.Add(365 * 24 * time.Hour)

	template := x509.Certificate{
		SerialNumber: serialNumber,
		Subject: pkix.Name{
			Organization: []string{organization},
			CommonName:   domain,
		},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{domain},
	}

	// If wildcard, also add the base domain
	if strings.HasPrefix(domain, "*.") {
		baseDomain := domain[2:]
		template.DNSNames = append(template.DNSNames, baseDomain)
	}

	certDER, err := x509.CreateCertificate(rand.Reader, &template, &template, &privateKey.PublicKey, privateKey)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to create certificate: %w", err)
	}

	keyDER, err := x509.MarshalECPrivateKey(privateKey)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to marshal private key: %w", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to create TLS certificate: %w", err)
	}
	if pair.Leaf == nil {
		if pair.Leaf, err = x509.ParseCertificate(certDER); err != nil {
			return nil, nil, nil, err
		}
	}
	return &pair, certPEM, keyPEM, nil
}

// writeCertToDisk saves a self-signed certificate and its key. It only replaces
// files that it has written itself.
func (m *Manager) writeCertToDisk(domain string, certPEM, keyPEM []byte) error {
	certPath, keyPath := m.paths(domain)
	if err := os.MkdirAll(filepath.Dir(certPath), 0o700); err != nil {
		return err
	}
	if m.ours(domain) {
		if err := errors.Join(os.Remove(certPath), os.Remove(keyPath)); err != nil {
			return err
		}
	}
	for _, path := range []string{certPath, keyPath} {
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("%s exists", path)
		}
	}
	for path, data := range map[string][]byte{keyPath: keyPEM, certPath: certPEM} {
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		_, err = file.Write(data)
		if err = errors.Join(err, file.Close()); err != nil {
			return err
		}
	}
	return nil
}

// GetTLSConfig returns a tls.Config configured to use this Manager's
// GetCertificate callback for dynamic certificate selection.
func (m *Manager) GetTLSConfig() *tls.Config {
	return &tls.Config{
		GetCertificate: m.GetCertificate,
		MinVersion:     tls.VersionTLS12,
		CipherSuites: []uint16{
			tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305,
			tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305,
		},
	}
}

// sanitizeDomainForPath converts a domain name to a safe directory name.
func sanitizeDomainForPath(domain string) string {
	return strings.ReplaceAll(domain, "*", "_wildcard")
}
