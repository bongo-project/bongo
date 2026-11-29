package agentgrpc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/bongo-project/bongo/internal/pipeline"
	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// startTestServer creates and starts an AgentServer on an ephemeral port.
// It returns the server, the gRPC client connection, and a cleanup function.
func startTestServer(t *testing.T) (*AgentServer, bongov1.AgentServiceClient, func()) {
	t.Helper()

	tmpDir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	blobs, err := store.NewBlobStore(tmpDir)
	if err != nil {
		t.Fatalf("create blob store: %v", err)
	}

	spoolDir := fmt.Sprintf("%s/spool", tmpDir)
	spool, err := pipeline.NewSpoolStore(spoolDir, logger)
	if err != nil {
		t.Fatalf("create spool store: %v", err)
	}

	// Go through the real Start (mutual TLS, ephemeral port).
	pki := newTestPKI(t)
	config := AgentServerConfig{
		Port:         0,
		BindHost:     "127.0.0.1",
		AgentTTL:     DefaultAgentTTL,
		ReapInterval: DefaultReapInterval,
		TLS:          pki.server,
	}

	srv := NewAgentServer(blobs, spool, logger, config)
	if err := srv.Start(); err != nil {
		t.Fatalf("start server: %v", err)
	}

	conn, err := grpc.NewClient(
		srv.ListenAddr(),
		grpc.WithTransportCredentials(pki.goodClientCreds(t)),
	)
	if err != nil {
		srv.Stop()
		t.Fatalf("dial server: %v", err)
	}

	client := bongov1.NewAgentServiceClient(conn)

	cleanup := func() {
		conn.Close()
		srv.Stop()
	}

	return srv, client, cleanup
}

func TestRegisterAgent(t *testing.T) {
	srv, client, cleanup := startTestServer(t)
	defer cleanup()

	tests := []struct {
		name    string
		req     *bongov1.RegisterRequest
		wantOK  bool
		wantErr bool
	}{
		{
			name: "valid registration",
			req: &bongov1.RegisterRequest{
				AgentId: "agent-1",
				Roles:   []string{"antispam", "antivirus"},
				Address: "127.0.0.1:9000",
				Meta:    map[string]string{"version": "1.0"},
			},
			wantOK: true,
		},
		{
			name: "missing agent_id",
			req: &bongov1.RegisterRequest{
				Roles: []string{"antispam"},
			},
			wantErr: true,
		},
		{
			name: "missing roles",
			req: &bongov1.RegisterRequest{
				AgentId: "agent-2",
			},
			wantErr: true,
		},
		{
			name: "re-register updates roles",
			req: &bongov1.RegisterRequest{
				AgentId: "agent-1",
				Roles:   []string{"antivirus"},
				Address: "127.0.0.1:9001",
			},
			wantOK: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := client.Register(context.Background(), tt.req)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if resp.Accepted != tt.wantOK {
				t.Errorf("accepted = %v, want %v", resp.Accepted, tt.wantOK)
			}
		})
	}

	// Verify registry state after all registrations.
	agent := srv.Registry().Get("agent-1")
	if agent == nil {
		t.Fatal("agent-1 not found in registry")
	}
	if agent.Address != "127.0.0.1:9001" {
		t.Errorf("address = %q, want %q", agent.Address, "127.0.0.1:9001")
	}
	// After re-registration, agent-1 should only have "antivirus".
	if len(agent.Roles) != 1 || agent.Roles[0] != "antivirus" {
		t.Errorf("roles = %v, want [antivirus]", agent.Roles)
	}
	// Old role mapping should be gone.
	if ids := srv.Registry().AgentsForRole("antispam"); len(ids) != 0 {
		t.Errorf("antispam agents = %v, want empty", ids)
	}
}

func TestHeartbeat(t *testing.T) {
	srv, client, cleanup := startTestServer(t)
	defer cleanup()

	// Register an agent first.
	_, err := client.Register(context.Background(), &bongov1.RegisterRequest{
		AgentId: "agent-hb",
		Roles:   []string{"antispam"},
		Address: "127.0.0.1:9000",
	})
	if err != nil {
		t.Fatalf("register: %v", err)
	}

	beforeHB := srv.Registry().Get("agent-hb").LastSeen

	// Small delay to ensure time difference is observable.
	time.Sleep(10 * time.Millisecond)

	resp, err := client.Heartbeat(context.Background(), &bongov1.HeartbeatRequest{
		AgentId: "agent-hb",
	})
	if err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	if !resp.Ok {
		t.Error("heartbeat ok = false, want true")
	}

	afterHB := srv.Registry().Get("agent-hb").LastSeen
	if !afterHB.After(beforeHB) {
		t.Errorf("LastSeen not updated: before=%v, after=%v", beforeHB, afterHB)
	}

	// Heartbeat for unregistered agent should fail.
	_, err = client.Heartbeat(context.Background(), &bongov1.HeartbeatRequest{
		AgentId: "unknown-agent",
	})
	if err == nil {
		t.Fatal("expected error for unregistered agent heartbeat")
	}
}

func TestStaleAgentRemoval(t *testing.T) {
	// Use a very short TTL for testing.
	tmpDir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	blobs, err := store.NewBlobStore(tmpDir)
	if err != nil {
		t.Fatalf("create blob store: %v", err)
	}

	spoolDir := fmt.Sprintf("%s/spool", tmpDir)
	spool, err := pipeline.NewSpoolStore(spoolDir, logger)
	if err != nil {
		t.Fatalf("create spool store: %v", err)
	}

	config := AgentServerConfig{
		AgentTTL:     50 * time.Millisecond,
		ReapInterval: 10 * time.Millisecond,
	}

	srv := NewAgentServer(blobs, spool, logger, config)

	// Register directly via the registry.
	srv.Registry().Register(&RegisteredAgent{
		ID:      "stale-agent",
		Roles:   []string{"antispam"},
		Address: "127.0.0.1:9000",
	})

	if srv.Registry().Count() != 1 {
		t.Fatalf("expected 1 agent, got %d", srv.Registry().Count())
	}

	// Wait for TTL to expire.
	time.Sleep(100 * time.Millisecond)

	// Manually trigger reap (instead of relying on background goroutine timing).
	removed := srv.Registry().ReapStale(config.AgentTTL)
	if removed != 1 {
		t.Errorf("reaped %d agents, want 1", removed)
	}

	if srv.Registry().Count() != 0 {
		t.Errorf("expected 0 agents after reap, got %d", srv.Registry().Count())
	}

	// Role mapping should also be cleaned up.
	if ids := srv.Registry().AgentsForRole("antispam"); len(ids) != 0 {
		t.Errorf("antispam agents after reap = %v, want empty", ids)
	}
}

func TestDepositMessage(t *testing.T) {
	_, client, cleanup := startTestServer(t)
	defer cleanup()

	envelope := &bongov1.QueueEnvelope{
		Id:         "msg-001",
		Sender:     "sender@example.com",
		Recipients: []string{"recipient@example.com"},
		ReceivedAt: time.Now().Unix(),
		SourceIp:   "192.168.1.1",
	}
	body := []byte("From: sender@example.com\r\nTo: recipient@example.com\r\nSubject: Test\r\n\r\nHello world")

	tests := []struct {
		name    string
		req     *bongov1.DepositRequest
		wantErr bool
	}{
		{
			name: "valid deposit",
			req: &bongov1.DepositRequest{
				Envelope: envelope,
				Message:  body,
			},
		},
		{
			name: "nil envelope",
			req: &bongov1.DepositRequest{
				Message: body,
			},
			wantErr: true,
		},
		{
			name: "empty message",
			req: &bongov1.DepositRequest{
				Envelope: envelope,
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := client.DepositMessage(context.Background(), tt.req)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if resp.BlobHash == "" {
				t.Error("blob_hash is empty")
			}
			if len(resp.BlobHash) != 64 {
				t.Errorf("blob_hash length = %d, want 64 (SHA-256 hex)", len(resp.BlobHash))
			}
		})
	}
}

// TestDepositMessageStripsTrusted covers a security-critical invariant: a
// caller-supplied QueueEnvelope claiming Trusted=true must never reach the
// spool with that value intact. The agent gRPC deposit channel has no
// transport credentials or per-caller authentication, so trust must remain a
// server-local decision derived from the SMTP session's own auth state, never
// something accepted over the wire.
func TestDepositMessageStripsTrusted(t *testing.T) {
	srv, client, cleanup := startTestServer(t)
	defer cleanup()

	envelope := &bongov1.QueueEnvelope{
		Id:         "msg-trust-001",
		Sender:     "attacker@evil.com",
		Recipients: []string{"victim@example.com"},
		ReceivedAt: time.Now().Unix(),
		Trusted:    true, // forged by the caller; must be stripped
	}
	body := []byte("From: attacker@evil.com\r\nTo: victim@example.com\r\nSubject: Test\r\n\r\nHello")

	resp, err := client.DepositMessage(context.Background(), &bongov1.DepositRequest{
		Envelope: envelope,
		Message:  body,
	})
	if err != nil {
		t.Fatalf("DepositMessage: %v", err)
	}
	if resp.BlobHash == "" {
		t.Fatal("blob_hash is empty")
	}

	envs, err := srv.spool.List("incoming")
	if err != nil {
		t.Fatalf("listing spool incoming: %v", err)
	}
	if len(envs) != 1 {
		t.Fatalf("expected 1 spooled envelope, got %d", len(envs))
	}
	if envs[0].Trusted {
		t.Error("caller-supplied Trusted=true on DepositMessage should be stripped before spooling")
	}
}

// TestDepositMessageDropsAttachmentPolicyState: a caller must not be able to
// skip the attachment policy by presetting its checked flag, nor forge the DKIM
// verdict the stage records when it strips a message. (Other caller-supplied
// flags and stage results are accepted today; that gap predates the stage.)
func TestDepositMessageDropsAttachmentPolicyState(t *testing.T) {
	srv, client, cleanup := startTestServer(t)
	defer cleanup()

	_, err := client.DepositMessage(context.Background(), &bongov1.DepositRequest{
		Envelope: &bongov1.QueueEnvelope{
			Sender:     "a@evil.com",
			Recipients: []string{"victim@example.com"},
			Flags:      pipeline.MsgFlagAttachmentChecked | pipeline.MsgFlagRulesChecked,
			Stages: []*bongov1.StageResult{
				{Stage: "attachment_policy", Action: "strip", DkimResult: "pass", DkimDomain: "bank.test"},
				{Stage: "rules", Action: "pass"},
			},
		},
		Message: []byte("From: a@evil.com\r\n\r\nx"),
	})
	if err != nil {
		t.Fatalf("DepositMessage: %v", err)
	}
	envs, err := srv.spool.List("incoming")
	if err != nil || len(envs) != 1 {
		t.Fatalf("spool: %v %d", err, len(envs))
	}
	if pipeline.HasFlag(envs[0].Flags, pipeline.MsgFlagAttachmentChecked) {
		t.Error("attachment checked flag survived the deposit")
	}
	for _, s := range envs[0].Stages {
		if s.Stage == "attachment_policy" {
			t.Errorf("forged attachment_policy result survived: %+v", s)
		}
	}
}

// TestDepositMessageStripsAuthUserID: the deposit listener is unauthenticated,
// so a caller-supplied AuthUserId must not reach the spool.
func TestDepositMessageStripsAuthUserID(t *testing.T) {
	srv, client, cleanup := startTestServer(t)
	defer cleanup()

	_, err := client.DepositMessage(context.Background(), &bongov1.DepositRequest{
		Envelope: &bongov1.QueueEnvelope{
			Id:         "msg-authuser-001",
			Sender:     "attacker@evil.com",
			Recipients: []string{"victim@example.com"},
			ReceivedAt: time.Now().Unix(),
			AuthUserId: "forged-user",
		},
		Message: []byte("From: attacker@evil.com\r\nTo: victim@example.com\r\nSubject: Test\r\n\r\nHello"),
	})
	if err != nil {
		t.Fatalf("DepositMessage: %v", err)
	}
	envs, err := srv.spool.List("incoming")
	if err != nil {
		t.Fatalf("listing spool incoming: %v", err)
	}
	if len(envs) != 1 {
		t.Fatalf("expected 1 spooled envelope, got %d", len(envs))
	}
	if got := envs[0].AuthUserId; got != "" {
		t.Errorf("spooled AuthUserId = %q, want empty", got)
	}
}

func TestFetchBlob(t *testing.T) {
	_, client, cleanup := startTestServer(t)
	defer cleanup()

	// Deposit a message first to get a blob.
	body := []byte("Subject: FetchBlob Test\r\n\r\nThis is a test message for blob fetch.")
	depositResp, err := client.DepositMessage(context.Background(), &bongov1.DepositRequest{
		Envelope: &bongov1.QueueEnvelope{
			Id:         "msg-fetch",
			Sender:     "test@example.com",
			Recipients: []string{"dest@example.com"},
		},
		Message: body,
	})
	if err != nil {
		t.Fatalf("deposit: %v", err)
	}

	// Fetch the blob back.
	stream, err := client.FetchBlob(context.Background(), &bongov1.FetchBlobRequest{
		BlobHash: depositResp.BlobHash,
	})
	if err != nil {
		t.Fatalf("fetch blob: %v", err)
	}

	var fetched []byte
	for {
		chunk, err := stream.Recv()
		if err != nil {
			break
		}
		fetched = append(fetched, chunk.Chunk...)
	}

	if string(fetched) != string(body) {
		t.Errorf("fetched content mismatch:\ngot:  %q\nwant: %q", fetched, body)
	}

	// Fetch non-existent blob.
	_, err = client.FetchBlob(context.Background(), &bongov1.FetchBlobRequest{
		BlobHash: "0000000000000000000000000000000000000000000000000000000000000000",
	})
	// For streaming RPCs, error may come on first Recv, not on initial call.
	// Ignore any error here.
	_ = err
}

// TestDepositMessageSplitsRecipients: a multi-recipient deposit (an older
// agent) becomes one single-recipient envelope per recipient with distinct
// ids and one shared blob.
func TestDepositMessageSplitsRecipients(t *testing.T) {
	srv, client, cleanup := startTestServer(t)
	defer cleanup()

	body := []byte("From: s@example.com\r\nSubject: Test\r\n\r\nHello")
	resp, err := client.DepositMessage(context.Background(), &bongov1.DepositRequest{
		Envelope: &bongov1.QueueEnvelope{
			Id:         "agent-supplied-id",
			Sender:     "s@example.com",
			Recipients: []string{"a@example.com", "b@example.com"},
			SpfResult:  "pass",
		},
		Message: body,
	})
	if err != nil {
		t.Fatalf("DepositMessage: %v", err)
	}

	envs, err := srv.spool.List("incoming")
	if err != nil {
		t.Fatal(err)
	}
	if len(envs) != 2 {
		t.Fatalf("envelopes = %d, want 2", len(envs))
	}
	if envs[0].Id == envs[1].Id {
		t.Error("envelopes share an id")
	}
	seen := map[string]bool{}
	for _, e := range envs {
		if len(e.Recipients) != 1 {
			t.Fatalf("envelope %s has %d recipients", e.Id, len(e.Recipients))
		}
		seen[e.Recipients[0]] = true
		if e.BlobHash != resp.BlobHash || e.SpfResult != "pass" {
			t.Errorf("envelope %s blob/spf mismatch: %+v", e.Id, e)
		}
	}
	if !seen["a@example.com"] || !seen["b@example.com"] {
		t.Errorf("recipients = %v", seen)
	}
}

func TestDepositMessageNoRecipients(t *testing.T) {
	_, client, cleanup := startTestServer(t)
	defer cleanup()
	_, err := client.DepositMessage(context.Background(), &bongov1.DepositRequest{
		Envelope: &bongov1.QueueEnvelope{Id: "x", Sender: "s@example.com"},
		Message:  []byte("Subject: x\r\n\r\ny"),
	})
	if err == nil {
		t.Fatal("expected error for deposit without recipients")
	}
}

// failingEnqueuer fails the n-th Enqueue (1-based) and delegates the rest.
type failingEnqueuer struct {
	*pipeline.SpoolStore
	failAt, calls int
}

func (f *failingEnqueuer) Enqueue(env *bongov1.QueueEnvelope) error {
	f.calls++
	if f.calls == f.failAt {
		return fmt.Errorf("injected enqueue failure")
	}
	return f.SpoolStore.Enqueue(env)
}

// TestDepositMessagePartialFailureRollsBack: when the second envelope cannot
// be written the deposit fails with Internal and the first is removed.
func TestDepositMessagePartialFailureRollsBack(t *testing.T) {
	srv, client, cleanup := startTestServer(t)
	defer cleanup()
	srv.enqueuer = &failingEnqueuer{SpoolStore: srv.spool, failAt: 2}

	_, err := client.DepositMessage(context.Background(), &bongov1.DepositRequest{
		Envelope: &bongov1.QueueEnvelope{
			Id:         "x",
			Sender:     "s@example.com",
			Recipients: []string{"a@example.com", "b@example.com"},
		},
		Message: []byte("Subject: x\r\n\r\ny"),
	})
	if status.Code(err) != codes.Internal {
		t.Fatalf("code = %v (err %v), want Internal", status.Code(err), err)
	}
	envs, lerr := srv.spool.List("incoming")
	if lerr != nil {
		t.Fatal(lerr)
	}
	if len(envs) != 0 {
		t.Fatalf("incoming has %d envelopes after failure, want 0", len(envs))
	}
}

// TestDepositMessageIgnoresCallerID: a caller-supplied id (here a traversal
// attempt) is never used as the spool file name.
func TestDepositMessageIgnoresCallerID(t *testing.T) {
	srv, client, cleanup := startTestServer(t)
	defer cleanup()
	_, err := client.DepositMessage(context.Background(), &bongov1.DepositRequest{
		Envelope: &bongov1.QueueEnvelope{
			Id:         "../processing/evil",
			Sender:     "s@example.com",
			Recipients: []string{"a@example.com"},
		},
		Message: []byte("Subject: x\r\n\r\ny"),
	})
	if err != nil {
		t.Fatal(err)
	}
	envs, lerr := srv.spool.List("incoming")
	if lerr != nil || len(envs) != 1 {
		t.Fatalf("envs=%d err=%v", len(envs), lerr)
	}
	if strings.Contains(envs[0].Id, "..") || envs[0].Id == "../processing/evil" {
		t.Errorf("caller id reached the spool: %q", envs[0].Id)
	}
}

// TestDepositMessageNoRecipientsStoresNoBlob proves a deposit without
// recipients is refused before the blob is written, so it leaves nothing for
// GC to reclaim.
func TestDepositMessageNoRecipientsStoresNoBlob(t *testing.T) {
	srv, client, cleanup := startTestServer(t)
	defer cleanup()

	body := []byte("From: a@example.com\r\nSubject: none\r\n\r\nno recipients")
	_, err := client.DepositMessage(context.Background(), &bongov1.DepositRequest{
		Envelope: &bongov1.QueueEnvelope{Sender: "a@example.com"},
		Message:  body,
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("DepositMessage err = %v, want InvalidArgument", err)
	}
	sum := sha256.Sum256(body)
	if srv.blobs.Exists(hex.EncodeToString(sum[:])) {
		t.Fatal("refused deposit stored its blob")
	}
}
