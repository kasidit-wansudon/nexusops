package tls

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNewManager(t *testing.T) {
	m := NewManager("/tmp/certs", "admin@example.com")
	if m == nil {
		t.Fatal("NewManager returned nil")
	}
	if m.certDir != "/tmp/certs" {
		t.Errorf("certDir = %q, want %q", m.certDir, "/tmp/certs")
	}
	if m.email != "admin@example.com" {
		t.Errorf("email = %q, want %q", m.email, "admin@example.com")
	}
	if m.domains == nil {
		t.Fatal("domains map is nil")
	}
	if m.certs == nil {
		t.Fatal("certs map is nil")
	}
	if len(m.domains) != 0 {
		t.Errorf("domains length = %d, want 0", len(m.domains))
	}
	if len(m.certs) != 0 {
		t.Errorf("certs length = %d, want 0", len(m.certs))
	}
}

func TestAddDomain(t *testing.T) {
	tests := []struct {
		name      string
		domain    string
		wantErr   bool
		errSubstr string
	}{
		{"valid domain", "example.com", false, ""},
		{"wildcard domain", "*.example.com", false, ""},
		{"empty domain", "", true, "cannot be empty"},
		{"whitespace domain", "   ", true, "cannot be empty"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(t.TempDir(), "test@example.com")
			err := m.AddDomain(tc.domain)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if tc.errSubstr != "" && !strings.Contains(err.Error(), tc.errSubstr) {
					t.Errorf("error = %q, want it to contain %q", err.Error(), tc.errSubstr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			// Verify domain was registered.
			normalizedDomain := strings.ToLower(strings.TrimSpace(tc.domain))
			m.mu.RLock()
			info, exists := m.domains[normalizedDomain]
			m.mu.RUnlock()
			if !exists {
				t.Fatalf("domain %q not found in domains map", normalizedDomain)
			}
			if info.Domain != normalizedDomain {
				t.Errorf("info.Domain = %q, want %q", info.Domain, normalizedDomain)
			}
			if !info.AutoRenew {
				t.Error("AutoRenew should be true for newly added domains")
			}
		})
	}
}

func TestAddDomainDuplicate(t *testing.T) {
	m := NewManager(t.TempDir(), "test@example.com")

	if err := m.AddDomain("example.com"); err != nil {
		t.Fatalf("first AddDomain failed: %v", err)
	}

	err := m.AddDomain("example.com")
	if err == nil {
		t.Fatal("expected error for duplicate domain, got nil")
	}
	if !strings.Contains(err.Error(), "already registered") {
		t.Errorf("error = %q, want it to contain 'already registered'", err.Error())
	}
}

func TestGetCertificate(t *testing.T) {
	tmpDir := t.TempDir()
	m := NewManager(tmpDir, "test@example.com")

	// Pre-generate and cache a certificate.
	generated, err := m.GenerateSelfSigned("cached.example.com")
	if err != nil {
		t.Fatalf("GenerateSelfSigned failed: %v", err)
	}
	m.mu.Lock()
	m.certs["cached.example.com"] = generated
	m.mu.Unlock()

	// GetCertificate should return the cached cert.
	hello := &tls.ClientHelloInfo{ServerName: "cached.example.com"}
	cert, err := m.GetCertificate(hello)
	if err != nil {
		t.Fatalf("GetCertificate returned error: %v", err)
	}
	if cert != generated {
		t.Error("GetCertificate did not return the cached certificate")
	}
}

func TestGetCertificateNilHello(t *testing.T) {
	m := NewManager(t.TempDir(), "test@example.com")

	_, err := m.GetCertificate(nil)
	if err == nil {
		t.Fatal("expected error for nil hello, got nil")
	}
	if !strings.Contains(err.Error(), "no server name") {
		t.Errorf("error = %q, want it to contain 'no server name'", err.Error())
	}
}

func TestGetCertificateEmptyServerName(t *testing.T) {
	m := NewManager(t.TempDir(), "test@example.com")

	hello := &tls.ClientHelloInfo{ServerName: ""}
	_, err := m.GetCertificate(hello)
	if err == nil {
		t.Fatal("expected error for empty server name, got nil")
	}
	if !strings.Contains(err.Error(), "no server name") {
		t.Errorf("error = %q, want it to contain 'no server name'", err.Error())
	}
}

func TestGetCertificateAutoGenerates(t *testing.T) {
	tmpDir := t.TempDir()
	m := NewManager(tmpDir, "test@example.com")

	// No cert cached, no cert on disk -- should auto-generate self-signed.
	hello := &tls.ClientHelloInfo{ServerName: "new.example.com"}
	cert, err := m.GetCertificate(hello)
	if err != nil {
		t.Fatalf("GetCertificate returned error: %v", err)
	}
	if cert == nil {
		t.Fatal("GetCertificate returned nil cert")
	}

	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatalf("ParseCertificate failed: %v", err)
	}
	found := false
	for _, dns := range leaf.DNSNames {
		if dns == "new.example.com" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("DNSNames = %v, want it to contain 'new.example.com'", leaf.DNSNames)
	}
}

func TestGenerateSelfSigned(t *testing.T) {
	tmpDir := t.TempDir()
	m := NewManager(tmpDir, "test@example.com")

	cert, err := m.GenerateSelfSigned("example.com")
	if err != nil {
		t.Fatalf("GenerateSelfSigned failed: %v", err)
	}
	if cert == nil {
		t.Fatal("GenerateSelfSigned returned nil")
	}
	if len(cert.Certificate) == 0 {
		t.Fatal("cert.Certificate is empty")
	}

	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatalf("ParseCertificate failed: %v", err)
	}

	if leaf.Subject.CommonName != "example.com" {
		t.Errorf("CommonName = %q, want %q", leaf.Subject.CommonName, "example.com")
	}
	found := false
	for _, dns := range leaf.DNSNames {
		if dns == "example.com" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("DNSNames = %v, want it to contain 'example.com'", leaf.DNSNames)
	}
	if len(leaf.Subject.Organization) == 0 || leaf.Subject.Organization[0] != "NexusOps Development" {
		t.Errorf("Organization = %v, want [NexusOps Development]", leaf.Subject.Organization)
	}

	// Certificate should be valid now and expire in ~365 days.
	now := time.Now()
	if now.Before(leaf.NotBefore) {
		t.Errorf("certificate NotBefore (%v) is in the future", leaf.NotBefore)
	}
	expectedExpiry := now.Add(365 * 24 * time.Hour)
	diff := leaf.NotAfter.Sub(expectedExpiry)
	if diff > time.Hour || diff < -time.Hour {
		t.Errorf("certificate expiry diff from 365 days = %v, want within 1 hour", diff)
	}

	// Domain metadata should be updated.
	m.mu.RLock()
	domainInfo, exists := m.domains["example.com"]
	m.mu.RUnlock()
	if !exists {
		t.Fatal("domain metadata not found after GenerateSelfSigned")
	}
	if domainInfo.ExpiresAt.IsZero() {
		t.Error("ExpiresAt is zero")
	}
	if domainInfo.AutoRenew {
		t.Error("AutoRenew should be false for self-signed certs")
	}
}

func TestGenerateSelfSignedWildcard(t *testing.T) {
	tmpDir := t.TempDir()
	m := NewManager(tmpDir, "test@example.com")

	cert, err := m.GenerateSelfSigned("*.example.com")
	if err != nil {
		t.Fatalf("GenerateSelfSigned failed: %v", err)
	}

	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatalf("ParseCertificate failed: %v", err)
	}

	hasWildcard := false
	hasBase := false
	for _, dns := range leaf.DNSNames {
		if dns == "*.example.com" {
			hasWildcard = true
		}
		if dns == "example.com" {
			hasBase = true
		}
	}
	if !hasWildcard {
		t.Error("DNSNames should contain '*.example.com'")
	}
	if !hasBase {
		t.Error("DNSNames should contain 'example.com' (base domain for wildcard)")
	}
}

func TestOnlyAllowedNamesGetACertificate(t *testing.T) {
	m := NewManager(t.TempDir(), "")
	m.Allow = func(domain string) bool { return domain == "shop.example.com" }
	if _, err := m.GetCertificate(&tls.ClientHelloInfo{ServerName: "random.example.com"}); err == nil {
		t.Error("a name without a service got a certificate")
	}
	if _, err := m.GetCertificate(&tls.ClientHelloInfo{ServerName: "shop.example.com"}); err != nil {
		t.Errorf("shop.example.com: %v", err)
	}
	m.Allow = nil
	if _, err := m.GetCertificate(&tls.ClientHelloInfo{ServerName: "../../outside"}); err == nil {
		t.Error("a name with a path was accepted")
	}
}

func TestWildcardIsLoadedFromDisk(t *testing.T) {
	dir := t.TempDir()
	if _, err := NewManager(dir, "").GenerateSelfSigned("*.example.com"); err != nil {
		t.Fatal(err)
	}
	m := NewManager(dir, "")
	if err := m.LoadCertificates(); err != nil {
		t.Fatal(err)
	}
	cert, err := m.GetCertificate(&tls.ClientHelloInfo{ServerName: "shop.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if cert.Leaf.Subject.CommonName != "*.example.com" {
		t.Errorf("got the certificate of %s", cert.Leaf.Subject.CommonName)
	}
}

// pair makes a certificate as somebody else would: it does not look like one of
// this program.
func pair(t *testing.T, name string, validFor time.Duration) (cert, key []byte) {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-48 * time.Hour), NotAfter: time.Now().Add(validFor), DNSNames: []string{name},
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &private.PublicKey, private)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

func put(t *testing.T, dir, name string, files map[string][]byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, name), 0o700); err != nil {
		t.Fatal(err)
	}
	for file, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name, file), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func served(t *testing.T, m *Manager, name string) []byte {
	t.Helper()
	cert, err := m.GetCertificate(&tls.ClientHelloInfo{ServerName: name})
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})
}

func TestFilesOfTheOwnerAreNeverChanged(t *testing.T) {
	const name = "shop.example.com"
	certA, keyA := pair(t, name, time.Hour)
	_, keyB := pair(t, name, time.Hour)
	old, oldKey := pair(t, name, -time.Hour)
	for title, files := range map[string]map[string][]byte{
		"key is not there yet": {"cert.pem": certA},
		"do not fit together":  {"cert.pem": certA, "key.pem": keyB},
		"expired":              {"cert.pem": old, "key.pem": oldKey},
	} {
		dir := t.TempDir()
		put(t, dir, name, files)
		m := NewManager(dir, "")
		first := served(t, m, name)
		if !bytes.Equal(first, served(t, m, name)) {
			t.Errorf("%s: every visitor gets another certificate", title)
		}
		entries, _ := os.ReadDir(filepath.Join(dir, name))
		if len(entries) != len(files) {
			t.Errorf("%s: files were added", title)
		}
		for file, want := range files {
			if got, _ := os.ReadFile(filepath.Join(dir, name, file)); !bytes.Equal(got, want) {
				t.Errorf("%s: %s was overwritten", title, file)
			}
		}
		put(t, dir, name, map[string][]byte{"cert.pem": certA, "key.pem": keyA})
		if !bytes.Equal(served(t, m, name), certA) {
			t.Errorf("%s: the complete pair is not served", title)
		}
	}
}

func TestRenewedCertificateIsServedWithoutARestart(t *testing.T) {
	for _, name := range []string{"shop.example.com", "_wildcard.example.com"} {
		dir := t.TempDir()
		m := NewManager(dir, "")
		served(t, m, "shop.example.com") // a visitor came before there was a certificate

		before, beforeKey := pair(t, "shop.example.com", time.Hour)
		put(t, dir, name, map[string][]byte{"cert.pem": before, "key.pem": beforeKey})
		if !bytes.Equal(served(t, m, "shop.example.com"), before) {
			t.Fatalf("%s: the self-signed certificate stays", name)
		}
		after, afterKey := pair(t, "shop.example.com", 2*time.Hour)
		put(t, dir, name, map[string][]byte{"cert.pem": after})
		if !bytes.Equal(served(t, m, "shop.example.com"), before) {
			t.Errorf("%s: half a renewal must not end the old certificate", name)
		}
		put(t, dir, name, map[string][]byte{"key.pem": afterKey})
		if !bytes.Equal(served(t, m, "shop.example.com"), after) {
			t.Errorf("%s: the renewed certificate is not served", name)
		}
	}
}

func TestSelfSignedSurvivesARestart(t *testing.T) {
	const name = "shop.example.com"
	dir := t.TempDir()
	first := served(t, NewManager(dir, ""), name)
	if !bytes.Equal(served(t, NewManager(dir, ""), name), first) {
		t.Error("a restart makes a new certificate")
	}
}
