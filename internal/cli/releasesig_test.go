package cli

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha512"
	"crypto/x509"
	"encoding/pem"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// useTestSigningKey swaps the compiled-in release key for a fresh one and
// returns a function that signs like the release workflow does.
func useTestSigningKey(t *testing.T) (*ecdsa.PrivateKey, func([]byte) []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	old := releaseSigningKeyPEM
	releaseSigningKeyPEM = pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	t.Cleanup(func() { releaseSigningKeyPEM = old })
	return priv, func(data []byte) []byte {
		digest := sha512.Sum512(data)
		sig, err := ecdsa.SignASN1(rand.Reader, priv, digest[:])
		if err != nil {
			t.Fatal(err)
		}
		return sig
	}
}

func archiveName() string {
	if runtime.GOOS == "windows" {
		return "cargoforge_" + runtime.GOOS + "_" + runtime.GOARCH + ".zip"
	}
	return "cargoforge_" + runtime.GOOS + "_" + runtime.GOARCH + ".tar.gz"
}

func TestVerifyChecksumsSignature(t *testing.T) {
	_, sign := useTestSigningKey(t)
	sums := []byte("abc  cargoforge_linux_amd64.tar.gz\n")
	if err := verifyChecksumsSignature(sums, sign(sums)); err != nil {
		t.Fatalf("a good signature failed: %v", err)
	}
	tampered := []byte("abd  cargoforge_linux_amd64.tar.gz\n")
	if err := verifyChecksumsSignature(tampered, sign(sums)); err == nil {
		t.Error("a signature over other content passed")
	}
	useTestSigningKey(t) // the compiled-in key is now a different one
	if err := verifyChecksumsSignature(sums, sign(sums)); err == nil {
		t.Error("a signature from another key passed")
	}
}

func TestAKeyThatIsNotP521IsRefused(t *testing.T) {
	priv, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	der, _ := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	old := releaseSigningKeyPEM
	releaseSigningKeyPEM = pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	t.Cleanup(func() { releaseSigningKeyPEM = old })
	if _, err := releaseSigningKey(); err == nil || !strings.Contains(err.Error(), "P-521") {
		t.Errorf("err = %v", err)
	}
}

func TestUpdateRefusesAReleaseWithoutAValidSignature(t *testing.T) {
	_, sign := useTestSigningKey(t)
	withVersion(t, "1.3.2")
	sums := []byte(strings.Repeat("0", 64) + "  " + archiveName() + "\n")

	releaseServer(t, "v1.4.0", map[string][]byte{"checksums.txt": sums, archiveName(): []byte("x")})
	if r := testApp(t, t.TempDir(), "", "update"); r.code != 1 || !strings.Contains(r.err.String(), "signature") {
		t.Errorf("no .sig: exit %d, err %q", r.code, r.err.String())
	}

	releaseServer(t, "v1.4.0", map[string][]byte{
		"checksums.txt":     sums,
		"checksums.txt.sig": sign([]byte("something else")),
		archiveName():       []byte("x"),
	})
	if r := testApp(t, t.TempDir(), "", "update"); r.code != 1 || !strings.Contains(r.err.String(), "isn't signed by the CargoForge release key") {
		t.Errorf("bad .sig: exit %d, err %q", r.code, r.err.String())
	}

	// The opt-out skips the signature, and the checksum still applies.
	t.Setenv(skipSignatureEnv, "1")
	if r := testApp(t, t.TempDir(), "", "update"); r.code != 1 || !strings.Contains(r.err.String(), "doesn't match its checksum") {
		t.Errorf("opt-out: exit %d, err %q", r.code, r.err.String())
	}
}

// The signature format is what `openssl dgst -sha512 -sign` writes, which
// is what the release workflow and install.sh use.
func TestOpenSSLSignaturesVerify(t *testing.T) {
	openssl, err := exec.LookPath("openssl")
	if err != nil {
		t.Skip("no openssl")
	}
	priv, _ := useTestSigningKey(t)
	dir := t.TempDir()
	der, _ := x509.MarshalECPrivateKey(priv)
	keyFile := filepath.Join(dir, "key.pem")
	_ = os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600)
	sums := filepath.Join(dir, "checksums.txt")
	_ = os.WriteFile(sums, []byte("abc  cargoforge_linux_amd64.tar.gz\n"), 0o644)
	if out, err := exec.Command(openssl, "dgst", "-sha512", "-sign", keyFile, "-out", sums+".sig", sums).CombinedOutput(); err != nil {
		t.Fatalf("openssl: %v %s", err, out)
	}
	data, _ := os.ReadFile(sums)
	sig, _ := os.ReadFile(sums + ".sig")
	if err := verifyChecksumsSignature(data, sig); err != nil {
		t.Fatal(err)
	}
}

func TestTheCompiledInKeyIsAP521Key(t *testing.T) {
	if _, err := releaseSigningKey(); err != nil {
		t.Fatal(err)
	}
}
