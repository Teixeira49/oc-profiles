package update

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"aead.dev/minisign"
)

// The files in testdata/minisign-cli were made with the minisign 2.0.1 CLI
// and a throwaway key pair whose secret half was deleted:
//
//	minisign -G [-E] -W -p t.pub -s t.key
//	minisign -S -s t.key -t "oc-profiles v9.9.9" -m checksums.txt -x checksums.txt.minisig
//
// Without -E the key is SLH-DSA-SHA2-128s (minisign 2 default); with -E it is
// Ed25519. They prove that what the maintainer's CLI writes verifies here.

func readCLIFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "minisign-cli", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestMinisignCLISignaturesVerify(t *testing.T) {
	sums := readCLIFixture(t, "checksums.txt")
	cases := []struct {
		key, sig string
		alg      uint16
	}{
		{"slhdsa.pub", "checksums.txt.slhdsa.minisig", minisign.SLHDSA},
		{"ed25519.pub", "checksums.txt.ed25519.minisig", minisign.EdDSA},
	}
	for _, c := range cases {
		t.Run(c.key, func(t *testing.T) {
			pk, err := parsePublicKey(readCLIFixture(t, c.key))
			if err != nil {
				t.Fatal(err)
			}
			if pk.Algorithm() != c.alg {
				t.Fatalf("algorithm = %#x, want %#x", pk.Algorithm(), c.alg)
			}
			sig := readCLIFixture(t, c.sig)
			if err := verifySignature(pk, sums, sig, "oc-profiles v9.9.9"); err != nil {
				t.Fatal(err)
			}
			if err := verifySignature(pk, sums, sig, "oc-profiles v9.9.8"); !errors.Is(err, ErrVerification) {
				t.Fatalf("wrong trusted comment: %v", err)
			}
			tampered := append([]byte("0000  evil\n"), sums...)
			if err := verifySignature(pk, tampered, sig, "oc-profiles v9.9.9"); !errors.Is(err, ErrVerification) {
				t.Fatalf("tampered checksums: %v", err)
			}
			if int64(len(sig)) > maxSignature {
				t.Fatalf("signature is %d bytes, over the %d-byte download limit", len(sig), maxSignature)
			}
		})
	}
}

func TestSignatureAlgorithmMustMatchKey(t *testing.T) {
	sums := readCLIFixture(t, "checksums.txt")
	slh, err := parsePublicKey(readCLIFixture(t, "slhdsa.pub"))
	if err != nil {
		t.Fatal(err)
	}
	ed, err := parsePublicKey(readCLIFixture(t, "ed25519.pub"))
	if err != nil {
		t.Fatal(err)
	}
	if err := verifySignature(ed, sums, readCLIFixture(t, "checksums.txt.slhdsa.minisig"), "oc-profiles v9.9.9"); !errors.Is(err, ErrVerification) {
		t.Fatalf("SLH-DSA signature accepted by an Ed25519 key: %v", err)
	}
	if err := verifySignature(slh, sums, readCLIFixture(t, "checksums.txt.ed25519.minisig"), "oc-profiles v9.9.9"); !errors.Is(err, ErrVerification) {
		t.Fatalf("Ed25519 signature accepted by an SLH-DSA key: %v", err)
	}
	// A legacy (non-prehashed) Ed25519 signature is still not an SLH-DSA one.
	_, edPriv, _ := keyFrom(t, minisign.GenerateEdDSAKey)
	legacy := minisign.SignWithComments(edPriv, sums, "oc-profiles v9.9.9", "legacy")
	if err := verifySignature(slh, sums, legacy, "oc-profiles v9.9.9"); !errors.Is(err, ErrVerification) {
		t.Fatalf("legacy Ed25519 signature accepted by an SLH-DSA key: %v", err)
	}
}

// TestInstallWithSLHDSAKey runs the whole install with an SLH-DSA release
// key, like the one minisign 2 generates by default.
func TestInstallWithSLHDSAKey(t *testing.T) {
	f := newFixture(t)
	_, f.priv, f.pubText = keyFrom(t, minisign.GenerateKey)
	f.signChecksums("oc-profiles v" + testTarget)
	if n := int64(len(f.files["checksums.txt.minisig"])); n <= 4<<10 || n > maxSignature {
		t.Fatalf("SLH-DSA signature is %d bytes", n)
	}
	u := f.updater(testCurrent)
	plan, err := u.Check(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.Install(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	f.assertDir("oc-profiles", "oc-profiles.old")
}
