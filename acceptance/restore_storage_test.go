package acceptance

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/blob/blobtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/blob/s3"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/dockertest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets/openbao"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets/secretstest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/store"
)

func recoveryDocker(t *testing.T, in []byte, args ...string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := dockertest.CLI(ctx, args...)
	cmd.Stdin = bytes.NewReader(in)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("recovery docker %s: %v", args[0], err)
	}
	return out
}

func recoveryContainer(t *testing.T, port string, volumes map[string][]byte, args ...string) (string, string) {
	t.Helper()
	// Keep the fixture labels, replacing "run -d" with "create". Even a
	// failed start can leave a container and its anonymous volumes behind.
	run := dockertest.RunArgs("recovery", "-p", "127.0.0.1:0:"+port)
	create := append([]string{"create"}, run[2:]...)
	id := strings.TrimSpace(string(recoveryDocker(t, nil, append(create, args...)...)))
	if id == "" {
		t.Fatal("missing fixture container ID")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := dockertest.CLI(ctx, "rm", "-f", "-v", id).Run(); err != nil {
			t.Errorf("reap recovery container %s: %v", id, err)
		}
	})
	// Install the cold snapshot before the image starts for the first time.
	for dir, data := range volumes {
		recoveryDocker(t, data, "cp", "-a", "-", id+":"+dir)
	}
	recoveryDocker(t, nil, "start", id)
	addr := strings.TrimSpace(string(recoveryDocker(t, nil, "port", id, port+"/tcp")))
	if host, _, err := net.SplitHostPort(addr); err != nil || host != "127.0.0.1" {
		t.Fatalf("unexpected recovery endpoint %q", addr)
	}
	return id, addr
}

func recoveryReady(t *testing.T, service string, probe func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		err := probe(ctx)
		if err == nil {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s not ready: %v", service, err)
		case <-ticker.C:
		}
	}
}

func recoveryDatabase(t *testing.T, dump []byte) (string, *pgxpool.Pool) {
	t.Helper()
	id, addr := recoveryContainer(t, "5432", nil, "-e", "POSTGRES_PASSWORD=test", "postgres:16-alpine")
	dsn := "postgres://postgres:test@" + addr + "/postgres?sslmode=disable"
	recoveryReady(t, "Postgres", func(ctx context.Context) error {
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			return err
		}
		return conn.Close(ctx)
	})
	if dump != nil {
		// Replay the schema and its migration ledger into an empty database
		// before any platform process gets a chance to migrate it.
		recoveryDocker(t, dump, "exec", "-i", id, "pg_restore", "--exit-on-error", "--single-transaction", "-U", "postgres", "-d", "postgres")
	}
	pool, err := store.Open(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return id, pool
}

func stopRecoveryStore(t *testing.T, id string) {
	t.Helper()
	recoveryDocker(t, nil, "stop", id)
	if got := strings.TrimSpace(string(recoveryDocker(t, nil, "inspect", "-f", "{{.State.ExitCode}}", id))); got != "0" {
		t.Fatalf("store shutdown exited %s", got)
	}
}

func recoveryHealth(t *testing.T, url string, want int) {
	t.Helper()
	recoveryReady(t, url, func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		res.Body.Close()
		if res.StatusCode != want {
			return fmt.Errorf("status %d, want %d", res.StatusCode, want)
		}
		return nil
	})
}

func recoveryObjects(t *testing.T, data []byte) (string, *s3.Store) {
	t.Helper()
	var volumes map[string][]byte
	if data != nil {
		volumes = map[string][]byte{"/data": data}
	}
	id, addr := recoveryContainer(t, "9000", volumes, "-e", "MINIO_ROOT_USER="+blobtest.RootUser,
		"-e", "MINIO_ROOT_PASSWORD="+blobtest.RootPassword, blobtest.Image, "server", "/data")
	// /minio/health/ready can answer 200 before the first bucket lookup
	// works (#208). Wait for the S3 operation itself on one deadline.
	var blobs *s3.Store
	recoveryReady(t, "recovery bucket", func(ctx context.Context) error {
		var err error
		blobs, err = s3.New(ctx, s3.Config{
			Endpoint: addr, AccessKey: blobtest.RootUser, SecretKey: blobtest.RootPassword, Bucket: "recovery-files",
		})
		return err
	})
	return id, blobs
}

// Use the bundled file backend and static auto-unseal. A dev-mode
// server would throw away the very key the restore has to recover.
func recoveryBao(t *testing.T, seal, token string, volumes map[string][]byte) (string, *openbao.Cipher) {
	t.Helper()
	const config = `{"storage":{"file":{"path":"/openbao/file"}},
        "listener":[{"tcp":{"address":"0.0.0.0:8200","tls_disable":true}}],
        "seal":{"static":{"current_key_id":"dev-1","current_key":"env://BAO_STATIC_KEY"}},
        "disable_mlock":true}`
	id, addr := recoveryContainer(t, "8200", volumes,
		"-v", "/openbao/init", "-e", "BAO_ADDR=http://127.0.0.1:8200",
		"-e", "BAO_STATIC_KEY="+seal, "-e", "BAO_LOCAL_CONFIG="+config,
		"-e", "BAO_PLATFORM_TOKEN="+token, "-e", "BAO_TRANSIT_KEY=recovery",
		secretstest.Image, "server")
	url := "http://" + addr
	// Require the restored instance to unseal with its existing data
	// before the init script can mint anything.
	status := http.StatusNotImplemented
	if volumes != nil {
		status = http.StatusOK
	}
	recoveryHealth(t, url+"/v1/sys/health", status)
	script, err := os.ReadFile("../deploy/compose/openbao-init.sh")
	if err != nil {
		t.Fatal(err)
	}
	recoveryDocker(t, script, "exec", "-i", "-u", "0", id, "/bin/sh", "-s")
	cipher, err := openbao.New(t.Context(), openbao.Config{Address: url, Token: token, Key: "recovery"})
	if err != nil {
		t.Fatal(err)
	}
	return id, cipher
}
