package gcpkms_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"cloud.google.com/go/kms/apiv1/kmspb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets/gcpkms"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets/gcpkms/gcpkmstest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets/secretstest"
)

func newCipher(t *testing.T) *gcpkms.Cipher {
	t.Helper()
	c, err := gcpkms.New(context.Background(), gcpkms.Config{
		KeyName: gcpkmstest.KeyName,
		Client:  gcpkmstest.NewClient(t),
	})
	if err != nil {
		t.Fatalf("gcpkms.New: %v", err)
	}
	return c
}

// The same suite every other backend passes. It is what makes "a cipher" mean
// one thing across three very different implementations.
func TestContract(t *testing.T) {
	secretstest.Run(t, func(t *testing.T) secrets.Cipher { return newCipher(t) })
}

func TestAMisbehavingServiceIsRefused(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, wantIn string
		mangle       func(*kmspb.EncryptResponse)
	}{
		// "returned no ciphertext", not "no ciphertext": the latter is also a
		// substring of the nil-checksum guard's message, so deleting the
		// empty-ciphertext guard would leave this row passing on the wrong one.
		{"empty ciphertext with no checksum", "returned no ciphertext", func(r *kmspb.EncryptResponse) {
			r.Ciphertext = nil
			r.CiphertextCrc32C = nil
		}},
		// The same hole, arrived at from the other side: a checksum that is
		// PRESENT and zero. Only the empty-ciphertext guard refuses this one —
		// the nil-wrapper guard sees a wrapper, and the comparison sees
		// CRC32C("") == 0 == the reported value, so it agrees.
		{"empty ciphertext with a zero checksum", "returned no ciphertext", func(r *kmspb.EncryptResponse) {
			r.Ciphertext = nil
			r.CiphertextCrc32C = wrapperspb.Int64(0)
		}},
		{"no ciphertext checksum", "no ciphertext checksum", func(r *kmspb.EncryptResponse) {
			r.CiphertextCrc32C = nil
		}},
		{"wrong ciphertext checksum", "checksum mismatch", func(r *kmspb.EncryptResponse) {
			r.CiphertextCrc32C = wrapperspb.Int64(r.GetCiphertextCrc32C().GetValue() ^ 1)
		}},
		{"AAD checksum not verified", "did not verify", func(r *kmspb.EncryptResponse) { r.VerifiedAdditionalAuthenticatedDataCrc32C = false }},
		{"wrapped key too long", "exceeds envelope length field", func(r *kmspb.EncryptResponse) { r.Ciphertext = make([]byte, 1<<16) }},
		{"request checksum not verified", "did not verify", func(r *kmspb.EncryptResponse) {
			r.VerifiedPlaintextCrc32C = false
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := gcpkmstest.NewClientFor(t, &mangling{
				KeyManagementServiceServer: gcpkmstest.NewServer(t, kmspb.ProtectionLevel_SOFTWARE),
				encrypt:                    tc.mangle,
			})
			// The startup probe seals too, so a service this broken cannot even
			// produce a cipher — which is the right moment to find out.
			_, err := gcpkms.New(ctx, gcpkms.Config{KeyName: gcpkmstest.KeyName, Client: client})
			if err == nil {
				t.Fatal("New accepted a service returning a corrupt response")
			}
			if !strings.Contains(err.Error(), tc.wantIn) {
				t.Errorf("error %q does not mention %q", err, tc.wantIn)
			}
		})
	}
}

// The decrypt half of the same contract, reached the same way.
func TestAMisbehavingDecryptIsRefused(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, wantIn string
		mangle       func(*kmspb.DecryptResponse)
	}{
		{"no plaintext checksum", "no plaintext checksum", func(r *kmspb.DecryptResponse) {
			r.PlaintextCrc32C = nil
		}},
		{"wrong plaintext checksum", "checksum mismatch", func(r *kmspb.DecryptResponse) {
			r.PlaintextCrc32C = wrapperspb.Int64(r.GetPlaintextCrc32C().GetValue() ^ 1)
		}},
		{"no plaintext at all", "no plaintext", func(r *kmspb.DecryptResponse) {
			r.Plaintext = nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := gcpkmstest.NewClientFor(t, &mangling{
				KeyManagementServiceServer: gcpkmstest.NewServer(t, kmspb.ProtectionLevel_SOFTWARE),
				decrypt:                    tc.mangle,
			})
			c, err := gcpkms.New(ctx, gcpkms.Config{KeyName: gcpkmstest.KeyName, Client: client})
			if err != nil {
				t.Fatalf("gcpkms.New: %v", err)
			}
			ct, keyID, err := c.Encrypt(ctx, []byte("round trip me"))
			if err != nil {
				t.Fatalf("Encrypt: %v", err)
			}
			_, err = c.Decrypt(ctx, ct, keyID)
			if err == nil {
				t.Fatal("Decrypt accepted a corrupt response")
			}
			if !strings.Contains(err.Error(), tc.wantIn) {
				t.Errorf("error %q does not mention %q", err, tc.wantIn)
			}
		})
	}
}

// mangling wraps the fake and corrupts one field of its answer, so the cipher's
// own response checks are the only thing standing between the corruption and a
// stored credential.
type mangling struct {
	kmspb.KeyManagementServiceServer
	encrypt func(*kmspb.EncryptResponse)
	decrypt func(*kmspb.DecryptResponse)
}

func (m *mangling) Encrypt(ctx context.Context, req *kmspb.EncryptRequest) (*kmspb.EncryptResponse, error) {
	resp, err := m.KeyManagementServiceServer.Encrypt(ctx, req)
	if err != nil || m.encrypt == nil {
		return resp, err
	}
	m.encrypt(resp)
	return resp, nil
}

func (m *mangling) Decrypt(ctx context.Context, req *kmspb.DecryptRequest) (*kmspb.DecryptResponse, error) {
	resp, err := m.KeyManagementServiceServer.Decrypt(ctx, req)
	if err != nil || m.decrypt == nil {
		return resp, err
	}
	m.decrypt(resp)
	return resp, nil
}

func TestTheCiphertextFormatMarker(t *testing.T) {
	ctx := context.Background()
	c := newCipher(t)
	ct, keyID, err := c.Encrypt(ctx, []byte("marked"))
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	const marker = "gcpkms:v2:"
	if !bytes.HasPrefix(ct, []byte(marker)) {
		t.Fatalf("ciphertext does not start with %q", marker)
	}
	raw := bytes.TrimPrefix(ct, []byte(marker))

	for _, tc := range []struct {
		name, wantIn string
		in           []byte
	}{
		{"unmarked", "format marker", raw},
		{"a newer format version", "version 3", append([]byte("gcpkms:v3:"), raw...)},
		{"marker and nothing else", "nothing else", []byte(marker)},
		{"a version that is not a number", "canonical", []byte("gcpkms:vX:payload")},
		// Canonical digits and still not a version: the overflow branch, which
		// the canonical-form check deliberately does not subsume.
		{"a version too large for an int", "not a number", []byte("gcpkms:v99999999999999999999:payload")},
		// A v1 row truncated inside its own marker: the prefix matched and there
		// is no terminator, the one unmark branch a partial write would reach.
		{"prefix with no terminator", "no version", []byte("gcpkms:v")},
		// Non-canonical digits this package could never have written. The marker
		// exists to say unambiguously which format wrote the bytes, so a
		// spelling it does not emit is not silently read as v1.
		{"a non-canonical version", "canonical", []byte("gcpkms:v01:payload")},
		{"a signed version", "canonical", []byte("gcpkms:v+1:payload")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.Decrypt(ctx, tc.in, keyID)
			if err == nil {
				t.Fatal("Decrypt accepted it")
			}
			if !strings.Contains(err.Error(), tc.wantIn) {
				t.Errorf("error %q does not mention %q", err, tc.wantIn)
			}
		})
	}
}

// A key name that is well-formed but wrong is the expensive mistake: Encrypt
// accepts a CryptoKeyVersion where Decrypt does not, so a deployment
// configured with one would seal credentials it could never unseal.
func TestNewRejectsKeyNamesThatAreNotACryptoKey(t *testing.T) {
	for _, name := range []string{
		"",
		"test-key",
		"projects/p/locations/l/keyRings/r",
		"projects/p/locations/l/keyRings/r/cryptoKeys/k/cryptoKeyVersions/1",
		"projects/p/locations/l/keyRings/r/cryptoKeys/",
		"/projects/p/locations/l/keyRings/r/cryptoKeys/k",
	} {
		if _, err := gcpkms.New(context.Background(), gcpkms.Config{
			KeyName: name, Client: gcpkmstest.NewClient(t),
		}); err == nil {
			t.Errorf("New accepted KeyName %q", name)
		}
	}
}

// A well-formed name the service will not serve — a typo, or an IAM binding
// that was never made — must stop the process at startup, not fail the first
// credential write hours later.
func TestNewProvesTheKeyIsUsable(t *testing.T) {
	_, err := gcpkms.New(context.Background(), gcpkms.Config{
		KeyName: "projects/somewhere-else/locations/global/keyRings/r/cryptoKeys/k",
		Client:  gcpkmstest.NewClient(t),
	})
	if err == nil {
		t.Fatal("New accepted a key the service does not hold")
	}
	if !strings.Contains(err.Error(), "probe encrypt") {
		t.Errorf("error %q does not say the startup probe failed", err)
	}
}

func TestEncryptRejectsEmptyPlaintext(t *testing.T) {
	if _, _, err := newCipher(t).Encrypt(context.Background(), nil); err == nil {
		t.Fatal("Encrypt accepted empty plaintext")
	}
}

// The live tier: the same contract against real Cloud KMS. Skipped unless
// RUN_LIVE_KMS_TESTS is set, and a hard failure — never a skip — when it is
// set and GCPKMS_KEY_NAME is not.
func TestLiveContract(t *testing.T) {
	keyName := gcpkmstest.LiveKeyName(t)
	secretstest.Run(t, func(t *testing.T) secrets.Cipher {
		c, err := gcpkms.New(context.Background(), gcpkms.Config{KeyName: keyName})
		if err != nil {
			t.Fatalf("gcpkms.New against real Cloud KMS: %v", err)
		}
		return c
	})
}

// Check a record larger than the raw Encrypt limits on the opted-in live key.
func TestLiveCeiling(t *testing.T) {
	keyName := gcpkmstest.LiveKeyName(t)
	ctx := context.Background()
	c, err := gcpkms.New(ctx, gcpkms.Config{KeyName: keyName})
	if err != nil {
		t.Fatalf("gcpkms.New against real Cloud KMS: %v", err)
	}
	checkEnvelope(t, c, 4<<20)
}

// The chart refuses a malformed key name at render time and the cipher refuses
// it at startup, with the same expression written twice — once in Go and once
// in a Helm template. Nothing else would notice the two drifting, so the rows
// below are the ones CI feeds to `helm template`, fed here to the real
// constructor: what the chart renders, the process must accept, and what the
// chart refuses, the process must refuse too.
func TestTheChartAndTheCipherAgreeOnKeyNames(t *testing.T) {
	for _, tc := range []struct {
		in     string
		accept bool
	}{
		{"projects/p/locations/global/keyRings/r/cryptoKeys/k", true},
		{"projects/my-project-123/locations/us-central1/keyRings/map/cryptoKeys/credentials", true},
		{"projects/p/locations/global/keyRings/r/cryptoKeys/k/cryptoKeyVersions/1", false},
		{"projects/p/locations/global/keyRings/r", false},
		{"my-key", false},
		// Cloud KMS's own id syntax for the ring and key segments.
		{"projects/p/locations/global/keyRings/has space/cryptoKeys/k", false},
		{"projects/p/locations/global/keyRings/r/cryptoKeys/has.dot", false},
		{"projects/p/locations/global/keyRings/" + strings.Repeat("a", 64) + "/cryptoKeys/k", false},
		{"projects/p/locations/global/keyRings/" + strings.Repeat("a", 63) + "/cryptoKeys/k", true},
	} {
		_, err := gcpkms.New(context.Background(), gcpkms.Config{
			KeyName: tc.in, Client: gcpkmstest.NewClient(t),
		})
		// An accepted name still fails the startup probe unless it is the one
		// the fake serves, so acceptance is judged on the SHAPE check alone:
		// a rejected shape names the resource-name rule, a probe failure does
		// not.
		shapeRejected := err != nil && strings.Contains(err.Error(), "is not a CryptoKey resource name")
		if shapeRejected == tc.accept {
			t.Errorf("New(%q): shape rejected = %v, want accepted = %v (err: %v)",
				tc.in, shapeRejected, tc.accept, err)
		}
	}
}
