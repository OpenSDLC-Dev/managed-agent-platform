package acceptance

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api/apitest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/blob"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/brain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/executor"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
	provideranthropic "github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider/anthropic"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/docker"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/sandboxtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/vaultresolve"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

// Both cases start from a quiescent snapshot. The source is stopped,
// and a new set of anonymous volumes is allocated on each restore.
func TestDisasterRecovery(t *testing.T) {
	p := takeRecoveryPoint(t)
	t.Run("restore", func(t *testing.T) {
		start := time.Now()
		_, cipher := recoveryBao(t, p.sealKey, p.platformToken, p.baoVolumes)
		_, pool := recoveryDatabase(t, p.dump)
		_, blobs := recoveryObjects(t, p.objects)
		cp := httptest.NewServer(api.NewHandler(pool, blobs, cipher, nil, apitest.PasswordLogin(pool)))
		defer cp.Close()
		client := recoveryClient(cp.URL, p.key)
		token, err := vaultresolve.MCPCredentialFor(workspace.WithID(t.Context(), workspace.Default), pool, cipher, []string{p.vaultID}, recoveryMCPURL)
		if err != nil || token != p.secret {
			t.Fatalf("restored bearer credential unavailable or changed: %v", err)
		}
		reader, size, err := blobs.Get(t.Context(), blob.FilesKey(p.fileID))
		if err != nil {
			t.Fatalf("read restored upload: %v", err)
		}
		body, err := io.ReadAll(reader)
		closeErr := reader.Close()
		if err != nil || closeErr != nil || string(body) != p.content || size != int64(len(p.content)) {
			t.Fatalf("restored upload differs: length=%d read=%v close=%v", size, err, closeErr)
		}
		if after := recoveryHistory(t, client, p.sessionID); !slices.Equal(after, p.before) {
			t.Fatalf("event replay changed across restore: %d before, %d after", len(p.before), len(after))
		}
		resumeRecoveryTask(t, pool, blobs, cipher, client, p.sessionID, p.content)
		var state string
		var claims int64
		err = pool.QueryRow(t.Context(), `SELECT state, claim_generation FROM work_items WHERE id=$1`, p.workID).Scan(&state, &claims)
		if err != nil || state != "stopped" || claims != 1 {
			t.Fatalf("original task after recovery: state=%q, claims=%d, err=%v", state, claims, err)
		}
		var jobs, uses, results int
		err = pool.QueryRow(t.Context(), `
			SELECT (SELECT count(*) FROM work_items WHERE session_id=$1 AND kind='tool_exec'),
			       count(*) FILTER (WHERE type='agent.tool_use'),
			       count(*) FILTER (WHERE type='agent.tool_result')
			  FROM events WHERE session_id=$1`, p.sessionID).Scan(&jobs, &uses, &results)
		if err != nil || jobs != 1 || uses != 1 || results != 1 {
			t.Fatalf("recovered task: jobs=%d, uses=%d, results=%d, err=%v", jobs, uses, results, err)
		}
		t.Logf("quiescent cut %s, %d events restored in %s", p.cut.Format(time.RFC3339Nano), len(p.before), time.Since(start))
	})
	t.Run("fresh-transit-key", func(t *testing.T) {
		// Same seal, policy, key name and platform token. Only the
		// matching transit key material is absent.
		_, fresh := recoveryBao(t, p.sealKey, p.platformToken, nil)
		_, pool := recoveryDatabase(t, p.dump)
		token, err := vaultresolve.MCPCredentialFor(workspace.WithID(t.Context(), workspace.Default), pool, fresh, []string{p.vaultID}, recoveryMCPURL)
		if !errors.Is(err, vaultresolve.ErrCredentialUnusable) || token != "" {
			t.Fatalf("fresh transit key must not open the backup: %v", err)
		}
		// The resolver also masks connectivity errors. Prove the replacement
		// can open its own ciphertext before accepting the negative control.
		sealed, key, err := fresh.Encrypt(t.Context(), []byte("probe"))
		if err != nil {
			t.Fatalf("replacement key failed to encrypt: %v", err)
		}
		if plain, err := fresh.Decrypt(t.Context(), sealed, key); err != nil || string(plain) != "probe" {
			t.Fatalf("replacement key failed to decrypt its own probe: %v", err)
		}
	})
}

const recoveryMCPURL = "https://recovery.example.invalid/mcp"

type recoveryPoint struct {
	dump, objects                      []byte
	baoVolumes                         map[string][]byte
	sealKey, platformToken, key        string
	vaultID, fileID, sessionID, workID string
	secret, content                    string
	before                             []string
	cut                                time.Time
}

func takeRecoveryPoint(t *testing.T) recoveryPoint {
	t.Helper()
	var seal [32]byte
	if _, err := rand.Read(seal[:]); err != nil {
		t.Fatal(err)
	}
	sealKey := base64.StdEncoding.EncodeToString(seal[:])
	platformToken, secret := rand.Text(), rand.Text()
	content := "recovery-" + rand.Text()
	db, pool := recoveryDatabase(t, nil)
	silo, blobs := recoveryObjects(t, nil)
	bao, cipher := recoveryBao(t, sealKey, platformToken, nil)
	cp := httptest.NewServer(api.NewHandler(pool, blobs, cipher, nil, apitest.PasswordLogin(pool)))
	defer cp.Close()
	key := apitest.SetupKey(t, pool, cp.URL)
	client := recoveryClient(cp.URL, key)
	vault, err := client.Beta.Vaults.New(t.Context(), sdk.BetaVaultNewParams{DisplayName: "backup"})
	if err != nil {
		t.Fatal(err)
	}
	vaultID := vault.ID
	_, err = client.Beta.Vaults.Credentials.New(t.Context(), vaultID, sdk.BetaVaultCredentialNewParams{
		Auth: sdk.BetaVaultCredentialNewParamsAuthUnion{OfStaticBearer: &sdk.BetaManagedAgentsStaticBearerCreateParams{
			Type: sdk.BetaManagedAgentsStaticBearerCreateParamsTypeStaticBearer, Token: secret, MCPServerURL: recoveryMCPURL,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	file, err := client.Beta.Files.Upload(t.Context(), sdk.BetaFileUploadParams{File: sdk.File(strings.NewReader(content), "proof.txt", "text/plain")})
	if err != nil {
		t.Fatal(err)
	}
	fileID := file.ID
	env, err := client.Beta.Environments.New(t.Context(), sdk.BetaEnvironmentNewParams{Name: "recovery"})
	if err != nil {
		t.Fatal(err)
	}
	s := scenario{t: t, ctx: t.Context(), client: client, envID: env.ID}
	agent := s.toolAgent("archive")
	session, err := client.Beta.Sessions.New(t.Context(), sdk.BetaSessionNewParams{
		Agent: sdk.BetaSessionNewParamsAgentUnion{OfString: sdk.String(agent)}, EnvironmentID: env.ID,
		Resources: []sdk.BetaSessionNewParamsResourceUnion{{OfFile: &sdk.BetaManagedAgentsFileResourceParams{
			Type: "file", FileID: fileID, MountPath: sdk.String("proof.txt"),
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	sessionID := session.ID
	source := scenarioSession{scenario: &s, id: sessionID}
	if err := source.send(message("Read the attached file.")); err != nil {
		t.Fatal(err)
	}
	// Commit the call, then quiesce before any executor can claim it.
	b, _ := recoveryBrain(t, pool, blobs, sseTurn{
		toolID: "toolu_recover", toolName: "read", toolInput: `{"file_path":"/mnt/session/uploads/proof.txt"}`, stop: "tool_use",
	})
	if found, err := b.RunOnce(t.Context()); err != nil || !found {
		t.Fatalf("initial turn: found=%v, err=%v", found, err)
	}
	var workID string
	if err := pool.QueryRow(t.Context(), `SELECT id FROM work_items WHERE session_id=$1 AND kind='tool_exec' AND state='queued' AND claim_generation=0`, sessionID).Scan(&workID); err != nil {
		t.Fatalf("expected a queued tool at the recovery point: %v", err)
	}
	before := recoveryHistory(t, client, sessionID)
	cut := time.Now().UTC()
	dump := recoveryDocker(t, nil, "exec", db, "pg_dump", "-Fc", "-U", "postgres", "postgres")
	stopRecoveryStore(t, silo)
	objects := recoveryDocker(t, nil, "cp", silo+":/data/.", "-")
	stopRecoveryStore(t, bao)
	baoVolumes := map[string][]byte{
		"/openbao/file": recoveryDocker(t, nil, "cp", bao+":/openbao/file/.", "-"),
		"/openbao/init": recoveryDocker(t, nil, "cp", bao+":/openbao/init/.", "-"),
	}
	if err := source.send(message("After the snapshot.")); err != nil {
		t.Fatal(err)
	}
	if len(recoveryHistory(t, client, sessionID)) <= len(before) {
		t.Fatal("post-backup write was not visible on the source")
	}
	pool.Close()
	stopRecoveryStore(t, db)
	return recoveryPoint{
		dump: dump, objects: objects, baoVolumes: baoVolumes,
		sealKey: sealKey, platformToken: platformToken, key: key,
		vaultID: vaultID, fileID: fileID, sessionID: sessionID, workID: workID,
		secret: secret, content: content, before: before, cut: cut,
	}
}

func recoveryClient(url, key string) sdk.Client {
	return sdk.NewClient(option.WithoutEnvironmentDefaults(), option.WithBaseURL(url), option.WithAPIKey(key), option.WithMaxRetries(0))
}

func recoveryHistory(t *testing.T, client sdk.Client, id string) []string {
	t.Helper()
	page, err := client.Beta.Sessions.Events.List(t.Context(), id, sdk.BetaSessionEventListParams{Limit: sdk.Int(100)})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Data) == 0 || page.NextPage != "" {
		t.Fatal("expected one non-empty page of events")
	}
	var history []string
	for _, e := range page.Data {
		history = append(history, e.RawJSON())
	}
	return history
}

func recoveryBrain(t *testing.T, pool *pgxpool.Pool, blobs blob.Store, turn sseTurn) (*brain.Brain, *scriptedAnthropicUpstream) {
	t.Helper()
	upstream := newScriptedAnthropicUpstream(t, []sseTurn{turn})
	cfg := provider.Config{Protocol: "anthropic", Model: topologyUpstreamModel, BaseURL: upstream.srv.URL, APIKey: topologyUpstreamSecret}
	reg, err := provider.NewRegistry([]provider.Route{{Model: "*", Config: cfg}}, map[string]provider.Factory{"anthropic": provideranthropic.New})
	if err != nil {
		t.Fatal(err)
	}
	return brain.New(pool, reg, blobs, brain.Config{PollInterval: 50 * time.Millisecond}), upstream
}

func resumeRecoveryTask(t *testing.T, pool *pgxpool.Pool, blobs blob.Store, cipher secrets.Cipher, client sdk.Client, id, content string) {
	t.Helper()
	sbx, err := docker.New(docker.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := sandboxtest.ReapSessions(sbx, []string{id}); err != nil {
			t.Errorf("reap recovery sandbox: %v", err)
		}
	})
	b, upstream := recoveryBrain(t, pool, blobs, sseTurn{text: "resumed", stop: "end_turn"})
	e := executor.New(pool, events.NewLog(pool), queue.New(pool), sbx, blobs, cipher, executor.Config{Image: sandboxImage, PollInterval: 50 * time.Millisecond})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	answer, errs := waitIdleStream(ctx, client, id)
	brainDone := runLoop(func() error { return b.Run(ctx) })
	execDone := runLoop(func() error { return e.Run(ctx) })
	defer func() {
		cancel()
		waitLoop(t, "brain", brainDone)
		waitLoop(t, "executor", execDone)
	}()
	select {
	case text := <-answer:
		if text != "resumed" {
			t.Fatal("missing response after restore")
		}
	case err := <-errs:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal("restored task did not finish:", ctx.Err())
	}
	// The idle event commits with a queued output harvest. Keep the
	// executor alive until that last work item settles too.
	recoveryReady(t, "restored session", func(ctx context.Context) error {
		var active int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM work_items WHERE session_id=$1 AND state <> 'stopped'`, id).Scan(&active); err != nil {
			t.Fatal(err)
		}
		if active > 0 {
			return fmt.Errorf("%d unfinished work items", active)
		}
		return nil
	})
	calls := upstream.recordedCalls()
	if len(calls) != 1 {
		t.Fatalf("got %d model calls after restore, want 1", len(calls))
	}
	replay := extractToolTurn(t, calls[0].Body, "read")
	if replay.isError || replay.prompt != "Read the attached file." || replay.followup != "" || replay.text != "1\t"+content+"\n" {
		t.Fatalf("unexpected replay after restore: %+v", replay)
	}
}
