// Package localtls gives the bridge a TLS certificate for localhost and a
// listener that serves plain and TLS connections on the same port.
//
// An https:// page can only reach the bridge over wss:// (WebTorrent skips
// ws:// trackers on https:// pages), so the bridge needs a certificate. It
// makes a self-signed one on first run and keeps it in the user's config
// directory, so that the browser exception the user grants once stays valid.
package localtls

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
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"
)

// Validity of a generated certificate. Browsers remember an exception per
// certificate, so a long life means fewer prompts. It is never sent to a CA.
const Validity = 5 * 365 * 24 * time.Hour

// Names the certificate covers.
var (
	DNSNames = []string{"localhost"}
	IPs      = []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}
)

// DefaultDir is ~/.config/spore-bridge (or the platform's equivalent).
func DefaultDir() (string, error) {
	d, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("cannot find the user config directory for the certificate: %w (set certFile and keyFile)", err)
	}
	return filepath.Join(d, "spore-bridge"), nil
}

// Result describes the certificate in use.
type Result struct {
	Cert      tls.Certificate
	CertFile  string
	KeyFile   string
	Generated bool // made on this run: the browser will ask to accept it
	SHA256    string
	NotAfter  time.Time
}

// LoadOrCreate loads certFile/keyFile. If both are in dir (the generated
// pair) and missing, unreadable, expired within a day or not covering
// localhost, a new pair is generated in their place. A pair the user
// configured elsewhere is only loaded, never replaced.
func LoadOrCreate(certFile, keyFile string, generated bool) (*Result, error) {
	if !generated {
		c, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("cannot load certFile %s / keyFile %s: %w", certFile, keyFile, err)
		}
		return result(c, certFile, keyFile, false)
	}
	if c, err := tls.LoadX509KeyPair(certFile, keyFile); err == nil {
		if r, err := result(c, certFile, keyFile, false); err == nil && usable(r) {
			return r, nil
		}
	}
	if err := generate(certFile, keyFile); err != nil {
		return nil, err
	}
	c, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("reading the certificate just generated: %w", err)
	}
	return result(c, certFile, keyFile, true)
}

func result(c tls.Certificate, certFile, keyFile string, generated bool) (*Result, error) {
	if len(c.Certificate) == 0 {
		return nil, errors.New("empty certificate")
	}
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		return nil, err
	}
	c.Leaf = leaf
	return &Result{Cert: c, CertFile: certFile, KeyFile: keyFile, Generated: generated, SHA256: Fingerprint(leaf), NotAfter: leaf.NotAfter}, nil
}

func usable(r *Result) bool {
	leaf := r.Cert.Leaf
	if time.Now().Add(24*time.Hour).After(leaf.NotAfter) || time.Now().Before(leaf.NotBefore) {
		return false
	}
	return leaf.VerifyHostname("localhost") == nil && leaf.VerifyHostname("127.0.0.1") == nil
}

// Fingerprint is the SHA-256 fingerprint as browsers show it (AB:CD:…).
func Fingerprint(c *x509.Certificate) string {
	sum := sha256Sum(c.Raw)
	out := make([]byte, 0, len(sum)*3)
	for i, b := range sum {
		if i > 0 {
			out = append(out, ':')
		}
		out = append(out, "0123456789ABCDEF"[b>>4], "0123456789ABCDEF"[b&15])
	}
	return string(out)
}

func generate(certFile, keyFile string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "localhost", Organization: []string{"spore-bridge (local, self-signed)"}},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(Validity),
		DNSNames:     DNSNames,
		IPAddresses:  IPs,
		// A server certificate, not a CA: Firefox refuses a CA certificate
		// used as a server's with an error that cannot be clicked past
		// (MOZILLA_PKIX_ERROR_CA_CERT_USED_AS_END_ENTITY).
		IsCA:                  false,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(certFile), 0o700); err != nil {
		return fmt.Errorf("cannot create %s for the certificate: %w", filepath.Dir(certFile), err)
	}
	if err := writeAtomic(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		return err
	}
	return writeAtomic(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
}

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return fmt.Errorf("cannot write %s: %w", path, err)
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("cannot write %s: %w", path, err)
	}
	return nil
}
