package gcpkms_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"sync"
	"testing"

	"cloud.google.com/go/kms/apiv1/kmspb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets/gcpkms"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets/gcpkms/gcpkmstest"
)

func TestEnvelopeAcrossProtectionLevels(t *testing.T) {
	for _, level := range []kmspb.ProtectionLevel{
		kmspb.ProtectionLevel_SOFTWARE, kmspb.ProtectionLevel_EXTERNAL, kmspb.ProtectionLevel_EXTERNAL_VPC,
		kmspb.ProtectionLevel_HSM, kmspb.ProtectionLevel_HSM_SINGLE_TENANT,
		kmspb.ProtectionLevel_PROTECTION_LEVEL_UNSPECIFIED,
	} {
		t.Run(level.String(), func(t *testing.T) {
			client := gcpkmstest.NewClientFor(t, gcpkmstest.NewServer(t, level))
			c, err := gcpkms.New(t.Context(), gcpkms.Config{KeyName: gcpkmstest.KeyName, Client: client})
			if err != nil {
				t.Fatal(err)
			}
			for _, size := range []int{4 << 20, 65537, 65536, 8193, 8192, 1} {
				checkEnvelope(t, c, size)
			}
		})
	}
}

func checkEnvelope(t *testing.T, c *gcpkms.Cipher, size int) {
	t.Helper()
	input := bytes.Repeat([]byte("k"), size)
	ct, id, err := c.Encrypt(t.Context(), input)
	if err != nil {
		t.Fatalf("seal %d bytes: %v", size, err)
	}
	if !bytes.HasPrefix(ct, []byte("gcpkms:v2:")) || id == "" {
		t.Fatalf("missing envelope or key ID for %d bytes", size)
	}
	got, err := c.Decrypt(t.Context(), ct, id)
	if err != nil || !bytes.Equal(got, input) {
		t.Fatalf("unseal %d bytes: got %d, err=%v", size, len(got), err)
	}
}

const v2 = "gcpkms:v2:"

// Observe requests on the server side of the normal gRPC transport.
type envelopeKMS struct {
	kmspb.KeyManagementServiceServer
	mu             sync.Mutex
	previous       []byte
	wraps, unwraps int
}

func (s *envelopeKMS) Encrypt(ctx context.Context, req *kmspb.EncryptRequest) (*kmspb.EncryptResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wraps++
	if len(req.Plaintext) != 32 || bytes.Equal(s.previous, req.Plaintext) || string(req.AdditionalAuthenticatedData) != v2+gcpkmstest.KeyName {
		return nil, status.Error(codes.InvalidArgument, "expected a new 32-byte key with envelope AAD")
	}
	s.previous = bytes.Clone(req.Plaintext)
	return s.KeyManagementServiceServer.Encrypt(ctx, req)
}

func (s *envelopeKMS) Decrypt(ctx context.Context, req *kmspb.DecryptRequest) (*kmspb.DecryptResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unwraps++
	if req.CiphertextCrc32C == nil || req.AdditionalAuthenticatedDataCrc32C == nil || string(req.AdditionalAuthenticatedData) != v2+gcpkmstest.KeyName {
		return nil, status.Error(codes.InvalidArgument, "missing envelope AAD or checksums")
	}
	return s.KeyManagementServiceServer.Decrypt(ctx, req)
}

func TestEnvelopeRPCsAndFraming(t *testing.T) {
	srv := &envelopeKMS{KeyManagementServiceServer: gcpkmstest.NewServer(t, kmspb.ProtectionLevel_HSM)}
	c, err := gcpkms.New(t.Context(), gcpkms.Config{KeyName: gcpkmstest.KeyName, Client: gcpkmstest.NewClientFor(t, srv)})
	if err != nil {
		t.Fatal(err)
	}
	checkEnvelope(t, c, 8193)
	checkEnvelope(t, c, 8193)
	ct, id, err := c.Encrypt(t.Context(), []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	n := int(binary.BigEndian.Uint16(ct[len(v2):]))
	end := len(v2) + 2 + n
	if end+12+len("secret")+16 != len(ct) {
		t.Fatal("unexpected envelope layout")
	}
	for _, invalid := range [][]byte{
		ct[:len(v2)+1], ct[:end-1], ct[:end+28],
		append([]byte(v2+"\x00\x00"), ct[end:]...),
		append([]byte(v2+"\xff\xff"), ct[end:]...),
	} {
		if got, err := c.Decrypt(t.Context(), invalid, id); err == nil || got != nil {
			t.Fatal("accepted an invalid length")
		}
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.wraps != 4 || srv.unwraps != 2 {
		t.Fatalf("got %d wraps including startup and %d unwraps, want 4 and 2", srv.wraps, srv.unwraps)
	}
}

func TestLegacyAndEnvelopeCoexist(t *testing.T) {
	ctx := t.Context()
	saved := gcpkmstest.NewServer(t, kmspb.ProtectionLevel_SOFTWARE)
	client := gcpkmstest.NewClientFor(t, saved)
	secret := bytes.Repeat([]byte("v"), 65536)
	// The original writer prefixed the raw KMS response, with no AAD.
	raw, err := client.Encrypt(ctx, &kmspb.EncryptRequest{Name: gcpkmstest.KeyName, Plaintext: secret})
	if err != nil {
		t.Fatal(err)
	}
	v1 := append([]byte("gcpkms:v1:"), raw.Ciphertext...)
	cfg := gcpkms.Config{KeyName: gcpkmstest.KeyName, Client: client}
	writer, err := gcpkms.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	envelope, id, err := writer.Encrypt(ctx, secret)
	if err != nil {
		t.Fatal(err)
	}
	// A new installation can pass the startup probe under the same key
	// name and still be unable to read anything from the backup.
	replacement := newCipher(t)
	for i, row := range [][]byte{v1, envelope} {
		if plain, err := replacement.Decrypt(ctx, row, id); status.Code(err) != codes.InvalidArgument || plain != nil {
			t.Errorf("replacement key: expected v%d ciphertext rejection, got %v", i+1, err)
		}
	}
	// Reconnect to the original key through a new client.
	reader, err := gcpkms.New(ctx, gcpkms.Config{KeyName: gcpkmstest.KeyName, Client: gcpkmstest.NewClientFor(t, saved)})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range [][]byte{v1, envelope, v1} {
		p, err := reader.Decrypt(ctx, row, id)
		if err != nil || !bytes.Equal(p, secret) {
			t.Fatalf("read mixed formats: %v", err)
		}
	}
	n := int(binary.BigEndian.Uint16(envelope[len(v2):]))
	wrapped := envelope[len(v2)+2 : len(v2)+2+n]
	if p, err := reader.Decrypt(ctx, append([]byte("gcpkms:v1:"), wrapped...), id); err == nil || p != nil {
		t.Fatal("wrapped data key accepted as a v1 secret")
	}
	for _, offset := range []int{len(v2) + 2, len(v2) + 2 + n, len(envelope) - 1} {
		invalid := bytes.Clone(envelope)
		invalid[offset] ^= 1
		if p, err := reader.Decrypt(ctx, invalid, id); err == nil || p != nil {
			t.Fatalf("accepted a modified field at offset %d", offset)
		}
	}
}

func TestEnvelopeRequiresAES256Key(t *testing.T) {
	srv := &mangling{KeyManagementServiceServer: gcpkmstest.NewServer(t, kmspb.ProtectionLevel_SOFTWARE), decrypt: func(resp *kmspb.DecryptResponse) {
		resp.Plaintext = resp.Plaintext[:16]
		resp.PlaintextCrc32C = wrapperspb.Int64(int64(crc32.Checksum(resp.Plaintext, crc32.MakeTable(crc32.Castagnoli))))
	}}
	c, err := gcpkms.New(t.Context(), gcpkms.Config{KeyName: gcpkmstest.KeyName, Client: gcpkmstest.NewClientFor(t, srv)})
	if err != nil {
		t.Fatal(err)
	}
	ct, id, err := c.Encrypt(t.Context(), []byte("credential"))
	if err != nil {
		t.Fatal(err)
	}
	if p, err := c.Decrypt(t.Context(), ct, id); err == nil || err.Error() != "gcpkms cipher: invalid data key length" || p != nil {
		t.Fatalf("unexpected result for a 16-byte key: %v", err)
	}
}
