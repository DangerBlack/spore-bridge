package localtls

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func paths(t *testing.T) (string, string) {
	d := filepath.Join(t.TempDir(), "spore-bridge")
	return filepath.Join(d, "cert.pem"), filepath.Join(d, "key.pem")
}

func TestGenerateThenReuse(t *testing.T) {
	cf, kf := paths(t)
	r1, err := LoadOrCreate(cf, kf, true)
	if err != nil {
		t.Fatal(err)
	}
	if !r1.Generated {
		t.Fatal("first run did not generate")
	}
	st, _ := os.Stat(kf)
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("key mode %v, want 0600", st.Mode().Perm())
	}
	leaf := r1.Cert.Leaf
	// Firefox refuses a CA certificate used as a server's, without override.
	if leaf.IsCA || !leaf.BasicConstraintsValid {
		t.Fatal("certificate must be a non-CA server certificate")
	}
	if len(leaf.ExtKeyUsage) != 1 || leaf.ExtKeyUsage[0] != x509.ExtKeyUsageServerAuth {
		t.Fatal("missing serverAuth")
	}
	for _, h := range []string{"localhost", "127.0.0.1", "::1"} {
		if err := leaf.VerifyHostname(h); err != nil {
			t.Errorf("%s: %v", h, err)
		}
	}
	if leaf.NotAfter.Before(time.Now().Add(4 * 365 * 24 * time.Hour)) {
		t.Fatalf("validity too short: %v", leaf.NotAfter)
	}
	// Second run: same certificate, so the browser exception still holds.
	r2, err := LoadOrCreate(cf, kf, true)
	if err != nil {
		t.Fatal(err)
	}
	if r2.Generated || r2.SHA256 != r1.SHA256 {
		t.Fatal("certificate not reused")
	}
}

func TestRegenerateWhenBroken(t *testing.T) {
	cf, kf := paths(t)
	r1, _ := LoadOrCreate(cf, kf, true)
	os.WriteFile(cf, []byte("garbage"), 0o644)
	r2, err := LoadOrCreate(cf, kf, true)
	if err != nil {
		t.Fatal(err)
	}
	if !r2.Generated || r2.SHA256 == r1.SHA256 {
		t.Fatal("broken certificate not replaced")
	}
}

func TestUserPairNeverReplaced(t *testing.T) {
	cf, kf := paths(t)
	os.MkdirAll(filepath.Dir(cf), 0o700)
	os.WriteFile(cf, []byte("garbage"), 0o644)
	os.WriteFile(kf, []byte("garbage"), 0o600)
	if _, err := LoadOrCreate(cf, kf, false); err == nil {
		t.Fatal("broken user pair accepted")
	}
	if b, _ := os.ReadFile(cf); string(b) != "garbage" {
		t.Fatal("user certificate overwritten")
	}
}

// One port: a plain HTTP client and a TLS client both reach the handler, and
// the handler can tell which.
func TestPlainAndTLSOnOnePort(t *testing.T) {
	cf, kf := paths(t)
	r, err := LoadOrCreate(cf, kf, true)
	if err != nil {
		t.Fatal(err)
	}
	inner, _ := net.Listen("tcp", "127.0.0.1:0")
	l := NewListener(inner, &tls.Config{Certificates: []tls.Certificate{r.Cert}})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprint(w, req.TLS != nil)
	})}
	go srv.Serve(l)
	defer srv.Close()
	port := inner.Addr().(*net.TCPAddr).Port

	// A silent client must not block others.
	silent, _ := net.Dial("tcp", inner.Addr().String())
	defer silent.Close()

	get := func(c *http.Client, url string) string {
		resp, err := c.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	if got := get(http.DefaultClient, fmt.Sprintf("http://127.0.0.1:%d/", port)); got != "false" {
		t.Fatalf("plain: %q", got)
	}
	pool := x509.NewCertPool()
	pool.AddCert(r.Cert.Leaf)
	tc := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
	if got := get(tc, fmt.Sprintf("https://localhost:%d/", port)); got != "true" {
		t.Fatalf("tls: %q", got)
	}
}
