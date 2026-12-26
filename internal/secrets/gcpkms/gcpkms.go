// Package gcpkms seals each secret locally under a fresh AES-256-GCM data
// key. Cloud KMS wraps that key. Rows written by the original direct-KMS
// cipher remain readable without a migration.
package gcpkms

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"regexp"
	"strconv"

	kms "cloud.google.com/go/kms/apiv1"
	"cloud.google.com/go/kms/apiv1/kmspb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

const (
	markerPrefix   = "gcpkms:v"
	envelopeMarker = markerPrefix + "2:"
	dataKeyBytes   = 32
	// NewGCMWithRandomNonce prepends a 12-byte nonce and appends a 16-byte tag.
	envelopeOverhead = 12 + 16
)

// keyNameRE matches a CryptoKey resource name and nothing else — notably not a
// CryptoKeyVersion. Encrypt would accept a version name and Decrypt would then
// refuse it, so a deployment configured with one would seal credentials it
// could never unseal.
//
// The key-ring and key segments are held to Cloud KMS's own id syntax
// (`[a-zA-Z0-9_-]{1,63}`) rather than "anything but a slash", so a typo is a
// startup failure instead of a NOT_FOUND on the first credential write. Project
// and location stay permissive: their syntaxes are Google-wide rather than KMS's,
// and refusing a name the service would have accepted is the worse error here.
//
// The chart carries the identical expression at render time — see
// templates/secret.yaml, and TestTheChartAndTheCipherAgreeOnKeyNames, which
// keeps the two from drifting.
var keyNameRE = regexp.MustCompile(
	`^projects/[^/]+/locations/[^/]+/keyRings/[a-zA-Z0-9_-]{1,63}/cryptoKeys/[a-zA-Z0-9_-]{1,63}$`)

// castagnoli is the CRC32C polynomial KMS's integrity fields use.
var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// Config names the key. Authentication is Application Default Credentials —
// Workload Identity on GKE — so no credential appears here.
type Config struct {
	// KeyName is the full CryptoKey resource name
	// (projects/P/locations/L/keyRings/R/cryptoKeys/K). It doubles as the
	// keyID stored beside each ciphertext.
	KeyName string

	// Client overrides the ADC-authenticated client New would build. Tests
	// point it at an in-process fake; the caller owns closing it.
	Client *kms.KeyManagementClient
}

// Cipher is the KMS-backed implementation of secrets.Cipher.
type Cipher struct {
	keyName string
	client  *kms.KeyManagementClient
}

// New validates the key name eagerly and proves the key is usable before
// returning, so a typo or a missing IAM binding fails at startup rather than
// on the first credential write (openbao.New's key-ensure, for the same
// reason).
//
// The proof is a throwaway Encrypt, deliberately. GetCryptoKey would be the
// obvious probe and needs cloudkms.cryptoKeys.get, which
// roles/cloudkms.cryptoKeyEncrypterDecrypter — the only role this backend
// otherwise requires — does not carry. Probing with the privilege the runtime
// path already needs keeps the deploy guide's IAM grant at exactly
// encrypt/decrypt (plan 20, Decision 11's least-privilege discipline).
func New(ctx context.Context, cfg Config) (*Cipher, error) {
	if !keyNameRE.MatchString(cfg.KeyName) {
		return nil, fmt.Errorf("gcpkms cipher: KeyName %q is not a CryptoKey resource name "+
			"(projects/P/locations/L/keyRings/R/cryptoKeys/K)", cfg.KeyName)
	}
	client, owned := cfg.Client, false
	if client == nil {
		var err error
		// No credential option: Application Default Credentials, which on GKE
		// is the Workload Identity binding. A deployment without one fails
		// here, naming what is missing.
		client, err = kms.NewKeyManagementClient(ctx)
		if err != nil {
			return nil, fmt.Errorf("gcpkms cipher: build client (Application Default Credentials): %w", err)
		}
		owned = true
	}
	c := &Cipher{keyName: cfg.KeyName, client: client}
	_, _, err := c.Encrypt(ctx, []byte("map-gcpkms-startup-probe"))
	if err != nil {
		// The client this function built owns a gRPC connection and is about to
		// become unreachable, so it is closed here; an injected one belongs to
		// the caller (Config.Client) and is left alone.
		if owned {
			_ = client.Close()
		}
		return nil, fmt.Errorf("gcpkms cipher: probe encrypt with %s: %w", c.keyName, err)
	}
	return c, nil
}

// Encrypt writes v2 || uint16be(wrapped key length) || wrapped key || nonce || ciphertext || tag.
// KMS authenticates the version and key name. The local AEAD authenticates the
// wrapped key. A legacy raw decrypt cannot turn a wrapped key into a secret.
func (c *Cipher) Encrypt(ctx context.Context, plaintext []byte) ([]byte, string, error) {
	if len(plaintext) == 0 {
		return nil, "", errors.New("gcpkms cipher: empty plaintext")
	}
	key := make([]byte, dataKeyBytes)
	defer clear(key)
	rand.Read(key)
	wrapped, err := c.wrapKey(ctx, key)
	if err != nil {
		return nil, "", fmt.Errorf("gcpkms cipher: wrap data key: %w", err)
	}
	aead, err := dataCipher(key)
	if err != nil {
		return nil, "", err
	}
	out := make([]byte, 0, len(envelopeMarker)+2+len(wrapped)+len(plaintext)+aead.Overhead())
	out = append(out, envelopeMarker...)
	out = binary.BigEndian.AppendUint16(out, uint16(len(wrapped)))
	out = append(out, wrapped...)
	return aead.Seal(out, nil, plaintext, wrapped), c.keyName, nil
}

func dataCipher(key []byte) (cipher.AEAD, error) {
	if len(key) != dataKeyBytes {
		return nil, errors.New("gcpkms cipher: invalid data key length")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func checksum(b []byte) *wrapperspb.Int64Value {
	return wrapperspb.Int64(int64(crc32.Checksum(b, castagnoli)))
}

func (c *Cipher) wrapKey(ctx context.Context, key []byte) ([]byte, error) {
	aad := []byte(envelopeMarker + c.keyName)
	resp, err := c.client.Encrypt(ctx, &kmspb.EncryptRequest{
		Name: c.keyName, Plaintext: key, PlaintextCrc32C: checksum(key),
		AdditionalAuthenticatedData: aad, AdditionalAuthenticatedDataCrc32C: checksum(aad),
	})
	if err != nil {
		return nil, err
	}
	if !resp.GetVerifiedPlaintextCrc32C() || !resp.GetVerifiedAdditionalAuthenticatedDataCrc32C() {
		return nil, errors.New("the service did not verify the request checksums")
	}
	wrapped := resp.GetCiphertext()
	if len(wrapped) == 0 {
		return nil, errors.New("the service returned no ciphertext")
	}
	if len(wrapped) > math.MaxUint16 {
		return nil, errors.New("wrapped data key exceeds envelope length field")
	}
	if resp.GetCiphertextCrc32C() == nil {
		return nil, errors.New("the response carried no ciphertext checksum")
	}
	if resp.GetCiphertextCrc32C().GetValue() != checksum(wrapped).GetValue() {
		return nil, errors.New("response checksum mismatch")
	}
	return wrapped, nil
}

// Decrypt dispatches on the stored marker only. Never retry a failed
// envelope as a legacy ciphertext.
func (c *Cipher) Decrypt(ctx context.Context, ciphertext []byte, keyID string) ([]byte, error) {
	if keyID != c.keyName {
		return nil, fmt.Errorf("gcpkms cipher: key %q not held (holding %q)", keyID, c.keyName)
	}
	version, payload, err := unmark(ciphertext)
	if err != nil {
		return nil, fmt.Errorf("gcpkms cipher: %w", err)
	}
	if version == 1 {
		return c.decryptKMS(ctx, payload, nil)
	}
	if len(payload) < 2 {
		return nil, errors.New("gcpkms cipher: truncated envelope")
	}
	n := int(binary.BigEndian.Uint16(payload))
	if n == 0 || len(payload) <= 2+n+envelopeOverhead {
		return nil, errors.New("gcpkms cipher: invalid envelope length")
	}
	wrapped, body := payload[2:2+n], payload[2+n:]
	key, err := c.decryptKMS(ctx, wrapped, []byte(envelopeMarker+c.keyName))
	if err != nil {
		return nil, err
	}
	defer clear(key)
	aead, err := dataCipher(key)
	if err != nil {
		return nil, err
	}
	plaintext, err := aead.Open(nil, nil, body, wrapped)
	if err != nil {
		return nil, fmt.Errorf("gcpkms cipher: open envelope: %w", err)
	}
	return plaintext, nil
}

func (c *Cipher) decryptKMS(ctx context.Context, ciphertext, aad []byte) ([]byte, error) {
	req := &kmspb.DecryptRequest{Name: c.keyName, Ciphertext: ciphertext, CiphertextCrc32C: checksum(ciphertext)}
	if aad != nil {
		req.AdditionalAuthenticatedData = aad
		req.AdditionalAuthenticatedDataCrc32C = checksum(aad)
	}
	resp, err := c.client.Decrypt(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("gcpkms cipher: decrypt: %w", err)
	}
	plaintext := resp.GetPlaintext()
	if len(plaintext) == 0 {
		return nil, errors.New("gcpkms cipher: decrypt returned no plaintext")
	}
	// A missing checksum and a present zero checksum are distinct.
	if resp.GetPlaintextCrc32C() == nil {
		clear(plaintext)
		return nil, errors.New("gcpkms cipher: decrypt: the response carried no plaintext checksum")
	}
	if resp.GetPlaintextCrc32C().GetValue() != checksum(plaintext).GetValue() {
		clear(plaintext)
		return nil, errors.New("gcpkms cipher: decrypt: response checksum mismatch")
	}
	return plaintext, nil
}

// unmark strips the format marker and reports what a marker this build does
// not understand actually is, rather than handing its payload to KMS.
func unmark(ciphertext []byte) (int, []byte, error) {
	rest, ok := bytes.CutPrefix(ciphertext, []byte(markerPrefix))
	if !ok {
		return 0, nil, fmt.Errorf("ciphertext does not carry the %q format marker", markerPrefix)
	}
	digits, payload, ok := bytes.Cut(rest, []byte(":"))
	if !ok || len(digits) == 0 {
		return 0, nil, errors.New("ciphertext's format marker carries no version")
	}
	// Canonical digits only. strconv.Atoi would read "+1" and "01" as 1, so a
	// marker this package could never have written would decode as v1 — and the
	// marker's whole job is to say unambiguously which format wrote the bytes.
	if !canonicalDigits(digits) {
		return 0, nil, errors.New("ciphertext's format version is not a canonical number")
	}
	// Canonical and still unusable: a run of digits long enough to overflow an
	// int. Atoi is what catches that, which is why the check above does not
	// replace it.
	version, err := strconv.Atoi(string(digits))
	if err != nil {
		return 0, nil, errors.New("ciphertext's format version is not a number this build can read")
	}
	if version != 1 && version != 2 {
		return 0, nil, fmt.Errorf("ciphertext is format version %d, this build understands versions 1 and 2", version)
	}
	if len(payload) == 0 {
		return 0, nil, errors.New("ciphertext carries a format marker and nothing else")
	}
	return version, payload, nil
}

// canonicalDigits reports whether b is a decimal integer written the one way
// this package writes one: digits only, no sign, and no leading zero.
func canonicalDigits(b []byte) bool {
	if len(b) == 0 || (len(b) > 1 && b[0] == '0') {
		return false
	}
	for _, c := range b {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
