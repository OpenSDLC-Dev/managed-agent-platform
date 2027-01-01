package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets/gcpkms"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets/gcpkms/gcpkmstest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets/local"
)

// Keep the error mapping for bounded ciphers independent of the KMS format.
const testSealLimit = 65536

type boundedCipher struct{ secrets.Cipher }

func (b boundedCipher) Encrypt(ctx context.Context, value []byte) ([]byte, string, error) {
	if len(value) > testSealLimit {
		return nil, "", fmt.Errorf("%w: test limit %d", secrets.ErrPlaintextTooLarge, testSealLimit)
	}
	return b.Cipher.Encrypt(ctx, value)
}

func boundedServer(t *testing.T) *tserver {
	t.Helper()
	c, err := local.New(local.Config{KeyID: "bounded", Key: bytes.Repeat([]byte{1}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	return newTestServerWithCipher(t, boundedCipher{c}, api.WithLoopbackProbeForTest())
}

func TestOversizeCredentialSecretIsRefusedWithAFourHundred(t *testing.T) {
	huge := strings.Repeat("k", testSealLimit+1)
	body := func() map[string]any {
		return map[string]any{"auth": map[string]any{
			"type":         "environment_variable",
			"secret_name":  "BIG_TOKEN",
			"secret_value": huge,
			"networking":   map[string]any{"type": "unrestricted"},
		}}
	}

	t.Run("the local cipher stores it", func(t *testing.T) {
		s := newTestServer(t)
		vaultID := createVault(t, s, "under the local cipher")
		status, resp := s.do("POST", "/v1/vaults/"+vaultID+"/credentials", body())
		if status != http.StatusOK {
			t.Fatalf("POST credentials = %d, want 200; body %v", status, resp)
		}
	})

	t.Run("bounded cipher refuses it, naming the limit", func(t *testing.T) {
		s := boundedServer(t)
		vaultID := createVault(t, s, "under test limit")

		status, resp := s.do("POST", "/v1/vaults/"+vaultID+"/credentials", body())
		if status != http.StatusBadRequest {
			t.Fatalf("POST credentials = %d, want 400 (a 500 here is the defect); body %v", status, resp)
		}
		errObj, _ := resp["error"].(map[string]any)
		if errObj["type"] != "invalid_request_error" {
			t.Errorf("error type = %v, want invalid_request_error", errObj["type"])
		}
		// The point of the classification is that the caller learns what to
		// shorten and by how much. A 400 saying "something went wrong" would
		// pass a status assertion and still be the defect.
		message, _ := errObj["message"].(string)
		for _, want := range []string{"65536", "test limit"} {
			if !strings.Contains(message, want) {
				t.Errorf("message %q does not mention %q", message, want)
			}
		}

		// And nothing was written: the seal happens before the transaction
		// opens, so a refusal must leave no row behind.
		var credentials int
		if err := s.pool.QueryRow(context.Background(),
			`SELECT count(*) FROM vault_credentials WHERE vault_id = $1`, vaultID).Scan(&credentials); err != nil {
			t.Fatalf("count credentials: %v", err)
		}
		if credentials != 0 {
			t.Errorf("a refused create left %d credential row(s) behind", credentials)
		}
	})

	t.Run("bounded cipher refuses an oversize update too", func(t *testing.T) {
		s := boundedServer(t)
		vaultID := createVault(t, s, "update under test limit")

		// A credential small enough to store, then grown past the ceiling.
		status, resp := s.do("POST", "/v1/vaults/"+vaultID+"/credentials", map[string]any{
			"auth": map[string]any{
				"type": "environment_variable", "secret_name": "TOKEN",
				"secret_value": "small", "networking": map[string]any{"type": "unrestricted"},
			},
		})
		if status != http.StatusOK {
			t.Fatalf("seed create = %d; body %v", status, resp)
		}
		credID, _ := resp["id"].(string)

		sealed := func() []byte {
			t.Helper()
			var ct []byte
			if err := s.pool.QueryRow(context.Background(),
				`SELECT secret_ciphertext FROM vault_credentials WHERE id = $1`, credID).Scan(&ct); err != nil {
				t.Fatalf("read stored ciphertext: %v", err)
			}
			return ct
		}
		before := sealed()
		if len(before) == 0 {
			t.Fatal("the seeded credential stored no ciphertext, so the comparison below would be vacuous")
		}

		status, resp = s.do("POST", "/v1/vaults/"+vaultID+"/credentials/"+credID, map[string]any{
			"auth": map[string]any{"type": "environment_variable", "secret_value": huge},
		})
		if status != http.StatusBadRequest {
			t.Fatalf("oversize update = %d, want 400 (a 500 here is the defect); body %v", status, resp)
		}
		errObj, _ := resp["error"].(map[string]any)
		if errObj["type"] != "invalid_request_error" {
			t.Errorf("error type = %v, want invalid_request_error", errObj["type"])
		}
		message, _ := errObj["message"].(string)
		if !strings.Contains(message, "65536") {
			t.Errorf("message %q does not name the limit", message)
		}
		// The create subtest proves a refusal writes no row; the update path's
		// equivalent is that it overwrites none. The re-seal runs before the
		// transaction opens, so the seeded ciphertext must still be exactly
		// what it was — a partial update here would leave a credential whose
		// stored secret nobody chose.
		if !bytes.Equal(before, sealed()) {
			t.Error("a refused update changed the stored ciphertext")
		}
	})
}

func largeRefresh(t *testing.T, s *tserver) (*oauthMCPFixture, string, string) {
	t.Helper()
	f := newOAuthMCPFixture(t)
	vaultID := createVault(t, s, "rotate large token")

	// A long stored secret also raises the response read cap for the grant.
	seeded := strings.Repeat("r", testSealLimit-2000)
	credID := createCredential(t, s, vaultID, map[string]any{
		"type": "mcp_oauth", "mcp_server_url": f.mcp.URL, "access_token": "at-original",
		"refresh": map[string]any{
			"client_id": "client-1", "refresh_token": seeded,
			"token_endpoint":      f.token.URL,
			"token_endpoint_auth": map[string]any{"type": "client_secret_basic", "client_secret": "cs-secret"},
		},
	})["id"].(string)

	f.grantJSON = fmt.Sprintf(
		`{"access_token":%q,"refresh_token":"rt-new","expires_in":3600,"token_type":"Bearer"}`,
		strings.Repeat("t", testSealLimit+500))

	return f, vaultID, credID
}

func TestAnOversizeRefreshedTokenIsRefusedWithAFourHundred(t *testing.T) {
	s := boundedServer(t)
	_, vaultID, credID := largeRefresh(t, s)
	status, resp := s.do("POST", validatePath(vaultID, credID), nil)
	if status != http.StatusBadRequest {
		t.Fatalf("validate with an oversize refreshed token = %d, want 400 (a 500 here is the defect); body %v",
			status, resp)
	}
	errObj, _ := resp["error"].(map[string]any)
	if errObj["type"] != "invalid_request_error" {
		t.Errorf("error type = %v, want invalid_request_error", errObj["type"])
	}
	message, _ := errObj["message"].(string)
	// Provenance is the whole point: the operator must read that their token
	// endpoint returned something too large, not that their own request was.
	for _, want := range []string{"token endpoint", "65536"} {
		if !strings.Contains(message, want) {
			t.Errorf("message %q does not mention %q", message, want)
		}
	}
	// And the refusal does not carry the token it refused to seal.
	if strings.Contains(message, strings.Repeat("t", 64)) {
		t.Error("the refusal echoed the token it refused to seal")
	}
}

func TestKMSVaultEnvelope(t *testing.T) {
	c, err := gcpkms.New(t.Context(), gcpkms.Config{KeyName: gcpkmstest.KeyName, Client: gcpkmstest.NewClient(t)})
	if err != nil {
		t.Fatal(err)
	}
	s := newTestServerWithCipher(t, c, api.WithLoopbackProbeForTest())
	check := func(t *testing.T, id string, want map[string]string) {
		t.Helper()
		var ct, auth []byte
		var key string
		if err := s.pool.QueryRow(t.Context(), `SELECT secret_ciphertext,secret_key_id,auth FROM vault_credentials WHERE id=$1`, id).Scan(&ct, &key, &auth); err != nil {
			t.Fatal(err)
		}
		if key != gcpkmstest.KeyName || !bytes.HasPrefix(ct, []byte("gcpkms:v2:")) {
			t.Fatal("missing v2 envelope or key ID")
		}
		raw, err := c.Decrypt(t.Context(), ct, key)
		if err != nil {
			t.Fatal(err)
		}
		var secrets map[string]string
		if err := json.Unmarshal(raw, &secrets); err != nil {
			t.Fatal(err)
		}
		for field, value := range want {
			if secrets[field] != value || bytes.Contains(auth, []byte(value)) || bytes.Contains(ct, []byte(value)) {
				t.Fatalf("%s not preserved exclusively in sealed material", field)
			}
		}
	}
	t.Run("body limit", func(t *testing.T) {
		vaultID := createVault(t, s, "KMS large secrets")
		path := "/v1/vaults/" + vaultID + "/credentials"
		const prefix = `{"auth":{"type":"environment_variable","secret_name":"BIG","networking":{"type":"unrestricted"},"secret_value":"`
		const suffix = `"}}`
		secret := strings.Repeat("k", (4<<20)-len(prefix)-len(suffix))
		status, resp := s.do("POST", path, prefix+secret+suffix)
		if status != http.StatusOK || resp["id"] == nil {
			t.Fatalf("create at 4 MiB returned %d", status)
		}
		id := resp["id"].(string)
		check(t, id, map[string]string{"secret_value": secret})
		next := strings.Repeat("x", testSealLimit+1)
		status, _ = s.do("POST", path+"/"+id, map[string]any{"auth": map[string]any{"type": "environment_variable", "secret_value": next}})
		if status != http.StatusOK {
			t.Fatalf("update returned %d", status)
		}
		check(t, id, map[string]string{"secret_value": next})
		status, _ = s.do("POST", path, prefix+secret+"x"+suffix)
		if status != http.StatusRequestEntityTooLarge {
			t.Fatalf("create one byte over 4 MiB returned %d", status)
		}
	})
	t.Run("refresh", func(t *testing.T) {
		f, vaultID, id := largeRefresh(t, s)
		status, resp := s.do("POST", validatePath(vaultID, id), nil)
		want := strings.Repeat("t", testSealLimit+500)
		if status != http.StatusOK || resp["status"] != "valid" || f.lastBearer != "Bearer "+want {
			t.Fatalf("large grant failed, status %d", status)
		}
		check(t, id, map[string]string{"access_token": want, "refresh_token": "rt-new", "client_secret": "cs-secret"})
	})
}
