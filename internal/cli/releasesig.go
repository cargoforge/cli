package cli

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha512"
	"crypto/x509"
	_ "embed"
	"encoding/pem"
	"errors"
	"os"
)

// Every release's checksums.txt is signed (ECDSA P-521 over SHA-512,
// DER-encoded, as `openssl dgst -sha512 -sign` writes it) into
// checksums.txt.sig by the release workflow (.goreleaser.yaml `signs`).
// The private key exists only as a secret in the cargoforge/cli repository;
// the public half is compiled in here and pasted into install.sh, so a
// release swapped on GitHub, or a tampered mirror, can't pass.
//
//go:embed release-signing-key.pem
var releaseSigningKeyPEM []byte

// skipSignatureEnv turns the check off, for installing an old release
// from before releases were signed. Nothing sets it by default.
const skipSignatureEnv = "CARGOFORGE_SKIP_SIGNATURE_CHECK"

func signatureCheckSkipped() bool { return os.Getenv(skipSignatureEnv) == "1" }

func releaseSigningKey() (*ecdsa.PublicKey, error) {
	block, _ := pem.Decode(releaseSigningKeyPEM)
	if block == nil {
		return nil, errors.New("this build has no release signing key; download the CLI again with the install script")
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := pub.(*ecdsa.PublicKey)
	if !ok || key.Curve != elliptic.P521() {
		return nil, errors.New("the release signing key isn't an ECDSA P-521 key")
	}
	return key, nil
}

// verifyChecksumsSignature checks sig over checksums.txt with the
// compiled-in release key.
func verifyChecksumsSignature(sums, sig []byte) error {
	key, err := releaseSigningKey()
	if err != nil {
		return err
	}
	digest := sha512.Sum512(sums)
	if !ecdsa.VerifyASN1(key, digest[:], sig) {
		return errors.New("checksums.txt isn't signed by the CargoForge release key; not installing it")
	}
	return nil
}
