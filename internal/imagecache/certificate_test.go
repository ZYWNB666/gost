package imagecache

import (
	"crypto/x509"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestGeneratedCAWorksAndIsNotOverwritten(t *testing.T) {
	for _, command := range []string{"bash", "openssl"} {
		if _, err := exec.LookPath(command); err != nil {
			t.Skipf("%s unavailable", command)
		}
	}
	dir := filepath.Join(t.TempDir(), "certificate directory")
	script := filepath.Join("..", "..", "scripts", "generate-image-cache-ca.sh")
	if output, err := exec.Command("bash", script, dir).CombinedOutput(); err != nil {
		t.Fatalf("generate CA: %v\n%s", err, output)
	}
	certFile, keyFile := filepath.Join(dir, "gost-ca.crt"), filepath.Join(dir, "gost-ca.key")
	certPEM, err := os.ReadFile(certFile)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM, err := os.ReadFile(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	keyInfo, err := os.Stat(keyFile)
	if err != nil || keyInfo.Mode().Perm() != 0600 {
		t.Fatal("private key must have mode 0600")
	}
	leaf, _, err := makeCertificate(certPEM, keyPEM, time.Now())
	if err != nil {
		t.Fatalf("GOST cannot use generated CA: %v", err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(certPEM)
	if _, err := leaf.Leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: Host}); err != nil {
		t.Fatalf("generated CA does not validate the GOST leaf: %v", err)
	}
	if err := exec.Command("bash", script, dir).Run(); err == nil {
		t.Fatal("script replaced an existing CA")
	}
	afterCert, err := os.ReadFile(certFile)
	if err != nil || string(afterCert) != string(certPEM) {
		t.Fatal("CA certificate changed on second invocation")
	}
	afterKey, err := os.ReadFile(keyFile)
	if err != nil || string(afterKey) != string(keyPEM) {
		t.Fatal("CA key changed on second invocation")
	}
}
