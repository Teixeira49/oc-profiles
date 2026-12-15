package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"aead.dev/minisign"
)

// parsePublicKey parses a minisign public key file: an Ed25519 key
// (minisign 0.x, or 2.x with -E) or an SLH-DSA-SHA2-128s key (the minisign
// 2.x default). Anything that is not a valid key (including a placeholder)
// means "no signing key".
func parsePublicKey(text []byte) (minisign.PublicKey, error) {
	var pk minisign.PublicKey
	if err := pk.UnmarshalText(bytes.TrimSpace(text)); err != nil {
		return minisign.PublicKey{}, fmt.Errorf("%w; update manually from %s", ErrNoSigningKey, ReleasesURL)
	}
	return pk, nil
}

// verifySignature checks that sig is a valid minisign signature of message
// by pk and that its trusted comment is exactly want. The signature
// algorithm must match the key, which the library enforces: an Ed25519 key
// accepts prehashed ("ED") and legacy ("Ed") signatures, an SLH-DSA key only
// SLH-DSA ("SL") signatures. Both the message and the trusted comment are covered by the
// signature, so a valid signature for another release cannot be replayed.
func verifySignature(pk minisign.PublicKey, message, sig []byte, want string) error {
	if !minisign.Verify(pk, message, sig) {
		return fmt.Errorf("%w: checksums.txt.minisig does not verify with the release signing key", ErrVerification)
	}
	var s minisign.Signature
	if err := s.UnmarshalText(sig); err != nil {
		return fmt.Errorf("%w: %v", ErrVerification, err)
	}
	if s.TrustedComment != want {
		return fmt.Errorf("%w: signature is for %q, expected %q", ErrVerification, s.TrustedComment, want)
	}
	return nil
}

// checksumFor returns the sha256 listed for name in a checksums.txt
// ("<hex>  <name>" lines). A missing, malformed or duplicated entry fails.
func checksumFor(checksums []byte, name string) ([]byte, error) {
	var found []byte
	for _, line := range strings.Split(string(checksums), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || strings.TrimPrefix(fields[1], "*") != name {
			continue
		}
		sum, err := hex.DecodeString(fields[0])
		if err != nil || len(sum) != 32 {
			return nil, fmt.Errorf("%w: malformed checksum for %s", ErrVerification, name)
		}
		if found != nil {
			return nil, fmt.Errorf("%w: checksums.txt lists %s twice", ErrVerification, name)
		}
		found = sum
	}
	if found == nil {
		return nil, fmt.Errorf("%w: checksums.txt has no entry for %s", ErrVerification, name)
	}
	return found, nil
}

// extractBinary copies the single regular file named binaryName at the root
// of a tar.gz archive into dst. Links, absolute or escaping paths, special
// files, duplicates and oversize entries reject the whole archive.
func extractBinary(archive []byte, maxBinary, maxTotal int64, dst io.Writer) error {
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return fmt.Errorf("%w: archive is not gzip: %v", ErrVerification, err)
	}
	defer gz.Close()
	limited := &capReader{r: gz, left: maxTotal}
	tr := tar.NewReader(limited)
	found := false
	for entries := 0; ; entries++ {
		if entries > maxArchiveEntries {
			return fmt.Errorf("%w: archive has too many entries", ErrVerification)
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if limited.exceeded {
				return fmt.Errorf("%w: archive is too large when decompressed", ErrVerification)
			}
			return fmt.Errorf("%w: reading archive: %v", ErrVerification, err)
		}
		name := hdr.Name
		clean := path.Clean(name)
		if strings.HasPrefix(name, "/") || clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(name, "\\") {
			return fmt.Errorf("%w: archive entry %q escapes the archive", ErrVerification, name)
		}
		switch hdr.Typeflag {
		case tar.TypeReg:
		case tar.TypeDir:
			continue
		default:
			return fmt.Errorf("%w: archive entry %q is not a regular file", ErrVerification, name)
		}
		if clean != binaryName {
			continue
		}
		if found {
			return fmt.Errorf("%w: archive contains %s twice", ErrVerification, binaryName)
		}
		if hdr.Size > maxBinary {
			return fmt.Errorf("%w: %s in the archive is too large (%d bytes)", ErrVerification, binaryName, hdr.Size)
		}
		n, err := io.Copy(dst, io.LimitReader(tr, maxBinary+1))
		if err != nil {
			return fmt.Errorf("extracting %s: %w", binaryName, err)
		}
		if n > maxBinary || n != hdr.Size {
			return fmt.Errorf("%w: %s in the archive has an unexpected size", ErrVerification, binaryName)
		}
		found = true
	}
	if !found {
		return fmt.Errorf("%w: archive has no %s binary", ErrVerification, binaryName)
	}
	return nil
}

// capReader fails once more than left bytes are read.
type capReader struct {
	r        io.Reader
	left     int64
	exceeded bool
}

func (c *capReader) Read(p []byte) (int, error) {
	if c.left <= 0 {
		c.exceeded = true
		return 0, errors.New("decompressed size limit exceeded")
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := c.r.Read(p)
	c.left -= int64(n)
	return n, err
}

// removeIfExists deletes path, ignoring a missing file.
func removeIfExists(path string) {
	if path != "" {
		_ = os.Remove(path)
	}
}
