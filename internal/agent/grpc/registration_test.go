package agentgrpc

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func validRegister() *bongov1.RegisterRequest {
	return &bongov1.RegisterRequest{
		AgentId: "node-1-imap",
		Roles:   []string{"imap"},
		Address: "127.0.0.1:9000",
		Meta:    map[string]string{"k": "v"},
		Version: "v1.2.3",
	}
}

func TestRegisterBounds(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(r *bongov1.RegisterRequest)
		wantErr bool
	}{
		{"valid", func(*bongov1.RegisterRequest) {}, false},
		{"empty version is allowed", func(r *bongov1.RegisterRequest) { r.Version = "" }, false},
		{"empty address is allowed", func(r *bongov1.RegisterRequest) { r.Address = "" }, false},
		{"empty id", func(r *bongov1.RegisterRequest) { r.AgentId = "" }, true},
		{"id too long", func(r *bongov1.RegisterRequest) { r.AgentId = strings.Repeat("a", 129) }, true},
		{"id max length", func(r *bongov1.RegisterRequest) { r.AgentId = strings.Repeat("a", 128) }, false},
		{"id with space", func(r *bongov1.RegisterRequest) { r.AgentId = "a b" }, true},
		{"id with slash", func(r *bongov1.RegisterRequest) { r.AgentId = "a/b" }, true},
		{"id with markup", func(r *bongov1.RegisterRequest) { r.AgentId = "<script>" }, true},
		{"no roles", func(r *bongov1.RegisterRequest) { r.Roles = nil }, true},
		{"too many roles", func(r *bongov1.RegisterRequest) {
			r.Roles = []string{"antispam", "antivirus", "caldav", "imap", "pop3", "smtp", "smtp", "imap", "pop3"}
		}, true},
		{"unknown role", func(r *bongov1.RegisterRequest) { r.Roles = []string{"bogus"} }, true},
		{"duplicate role", func(r *bongov1.RegisterRequest) { r.Roles = []string{"imap", "imap"} }, true},
		{"two roles", func(r *bongov1.RegisterRequest) { r.Roles = []string{"imap", "smtp"} }, false},
		{"address too long", func(r *bongov1.RegisterRequest) { r.Address = strings.Repeat("a", 251) + ":1234" }, true},
		{"address not host:port", func(r *bongov1.RegisterRequest) { r.Address = "nonsense" }, true},
		{"meta too many", func(r *bongov1.RegisterRequest) {
			r.Meta = map[string]string{}
			for i := range 17 {
				r.Meta[fmt.Sprintf("k%d", i)] = "v"
			}
		}, true},
		{"meta key too long", func(r *bongov1.RegisterRequest) { r.Meta = map[string]string{strings.Repeat("k", 65): "v"} }, true},
		{"meta value too long", func(r *bongov1.RegisterRequest) { r.Meta = map[string]string{"k": strings.Repeat("v", 257)} }, true},
		{"meta at limits", func(r *bongov1.RegisterRequest) {
			r.Meta = map[string]string{strings.Repeat("k", 64): strings.Repeat("v", 256)}
		}, false},
		{"version too long", func(r *bongov1.RegisterRequest) { r.Version = strings.Repeat("1", 65) }, true},
		{"version with space", func(r *bongov1.RegisterRequest) { r.Version = "v1 2" }, true},
		{"version with newline", func(r *bongov1.RegisterRequest) { r.Version = "v1\n2" }, true},
		{"version non-ASCII", func(r *bongov1.RegisterRequest) { r.Version = "v1é" }, true},
		{"version with markup", func(r *bongov1.RegisterRequest) { r.Version = "<b>" }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewAgentServer(nil, nil, quietLogger(), DefaultAgentServerConfig())
			req := validRegister()
			tt.mutate(req)
			_, err := s.Register(context.Background(), req)
			if tt.wantErr {
				if status.Code(err) != codes.InvalidArgument {
					t.Fatalf("err = %v, want InvalidArgument", err)
				}
				if s.Registry().Count() != 0 {
					t.Error("refused request was stored")
				}
				if req.AgentId != "" && strings.Contains(err.Error(), req.AgentId) {
					t.Error("error message echoes the input")
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if s.Registry().Count() != 1 {
				t.Error("valid request not stored")
			}
		})
	}
}

func TestRegistryCap(t *testing.T) {
	r := NewAgentRegistry()
	for i := range MaxRegisteredAgents {
		if err := r.Register(&RegisteredAgent{ID: fmt.Sprintf("a%d", i), Roles: []string{"imap"}}); err != nil {
			t.Fatalf("register %d: %v", i, err)
		}
	}
	if err := r.Register(&RegisteredAgent{ID: "new", Roles: []string{"imap"}}); err != ErrRegistryFull {
		t.Fatalf("new id at cap: err = %v, want ErrRegistryFull", err)
	}
	if err := r.Register(&RegisteredAgent{ID: "a0", Roles: []string{"smtp"}, Version: "v2"}); err != nil {
		t.Fatalf("existing id at cap: %v", err)
	}
	if got := r.Get("a0"); got == nil || got.Version != "v2" || got.Roles[0] != "smtp" {
		t.Errorf("existing id not updated: %+v", got)
	}
	if r.Count() != MaxRegisteredAgents {
		t.Errorf("count = %d", r.Count())
	}

	// Through the RPC the cap is ResourceExhausted.
	s := NewAgentServer(nil, nil, quietLogger(), DefaultAgentServerConfig())
	s.registry = r
	req := validRegister()
	req.AgentId = "overflow"
	if _, err := s.Register(context.Background(), req); status.Code(err) != codes.ResourceExhausted {
		t.Errorf("err = %v, want ResourceExhausted", err)
	}
}

func TestRegistryListReturnsSortedCopies(t *testing.T) {
	r := NewAgentRegistry()
	roles := []string{"imap"}
	meta := map[string]string{"k": "v"}
	for _, id := range []string{"c", "a", "b"} {
		if err := r.Register(&RegisteredAgent{ID: id, Roles: roles, Meta: meta, Address: "127.0.0.1:1", Version: "v1"}); err != nil {
			t.Fatal(err)
		}
	}
	roles[0] = "mutated"
	meta["k"] = "mutated"
	got := r.List()
	if len(got) != 3 || got[0].ID != "a" || got[1].ID != "b" || got[2].ID != "c" {
		t.Fatalf("List = %+v, want sorted a b c", got)
	}
	if got[0].Roles[0] != "imap" {
		t.Error("registry shares the caller's roles slice")
	}
	if r.Get("a").Meta["k"] != "v" {
		t.Error("registry shares the caller's meta map")
	}
	got[0].Roles[0] = "changed"
	got[0].ID = "zzz"
	if again := r.List(); again[0].ID != "a" || again[0].Roles[0] != "imap" {
		t.Error("mutating a List result changed the registry")
	}
	if got[1].Version != "v1" || got[1].LastSeen.IsZero() {
		t.Errorf("snapshot = %+v", got[1])
	}
}

func TestRegistryReaperStillRemovesStale(t *testing.T) {
	cfg := DefaultAgentServerConfig()
	cfg.AgentTTL = 20 * time.Millisecond
	cfg.ReapInterval = 10 * time.Millisecond
	s := NewAgentServer(nil, nil, quietLogger(), cfg)
	if err := s.registry.Register(&RegisteredAgent{ID: "x", Roles: []string{"imap"}}); err != nil {
		t.Fatal(err)
	}
	go s.reapLoop()
	defer close(s.stopReaper)
	deadline := time.Now().Add(5 * time.Second)
	for s.registry.Count() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if s.registry.Count() != 0 {
		t.Fatal("stale agent was not reaped")
	}
}

func startRegistrationServer(t *testing.T, pki *testPKI) *AgentServer {
	t.Helper()
	srv := NewRegistrationServer(quietLogger(), AgentServerConfig{
		BindHost: "127.0.0.1", AgentTTL: DefaultAgentTTL, ReapInterval: DefaultReapInterval, TLS: pki.server,
	})
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(srv.Stop)
	return srv
}

func TestRegistrationOnlyListenerOverMutualTLS(t *testing.T) {
	pki := newTestPKI(t)
	srv := startRegistrationServer(t, pki)
	conn, err := grpc.NewClient(srv.ListenAddr(), grpc.WithTransportCredentials(pki.goodClientCreds(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := bongov1.NewAgentServiceClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	t.Run("Register", func(t *testing.T) {
		resp, err := client.Register(ctx, validRegister())
		if err != nil || !resp.Accepted {
			t.Fatalf("Register = %v, %v", resp, err)
		}
		list := srv.Registry().List()
		if len(list) != 1 || list[0].Version != "v1.2.3" {
			t.Errorf("registry = %+v", list)
		}
	})
	t.Run("Heartbeat", func(t *testing.T) {
		if _, err := client.Heartbeat(ctx, &bongov1.HeartbeatRequest{AgentId: "node-1-imap"}); err != nil {
			t.Fatalf("Heartbeat: %v", err)
		}
	})
	t.Run("ProcessMessage", func(t *testing.T) {
		_, err := client.ProcessMessage(ctx, &bongov1.ProcessRequest{Envelope: &bongov1.QueueEnvelope{Id: "m"}, Message: []byte("x")})
		if status.Code(err) != codes.Unimplemented {
			t.Fatalf("err = %v, want Unimplemented", err)
		}
	})
	t.Run("DepositMessage", func(t *testing.T) {
		_, err := client.DepositMessage(ctx, &bongov1.DepositRequest{
			Envelope: &bongov1.QueueEnvelope{Id: "m", Sender: "a@example.com", Recipients: []string{"b@example.com"}},
			Message:  []byte("Subject: x\r\n\r\nbody\r\n"),
		})
		if status.Code(err) != codes.Unimplemented {
			t.Fatalf("err = %v, want Unimplemented", err)
		}
	})
	t.Run("FetchBlob", func(t *testing.T) {
		stream, err := client.FetchBlob(ctx, &bongov1.FetchBlobRequest{BlobHash: strings.Repeat("a", 64)})
		if err == nil {
			_, err = stream.Recv()
		}
		if status.Code(err) != codes.Unimplemented {
			t.Fatalf("err = %v, want Unimplemented", err)
		}
	})
	t.Run("oversized request refused", func(t *testing.T) {
		req := validRegister()
		req.Meta = map[string]string{"k": strings.Repeat("v", 128<<10)}
		if _, err := client.Register(ctx, req); err == nil {
			t.Fatal("128 KiB request accepted")
		}
	})
}

func TestRegistrationOnlyRefusesClientWithoutCertificate(t *testing.T) {
	pki := newTestPKI(t)
	srv := startRegistrationServer(t, pki)
	conn, err := grpc.NewClient(srv.ListenAddr(), grpc.WithTransportCredentials(pki.clientCreds(nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := bongov1.NewAgentServiceClient(conn).Register(ctx, validRegister()); err == nil {
		t.Fatal("Register without a client certificate succeeded")
	}
	if srv.Registry().Count() != 0 {
		t.Error("an unauthenticated client registered")
	}
}

func TestStopTwiceDoesNotPanic(t *testing.T) {
	pki := newTestPKI(t)
	srv := startRegistrationServer(t, pki)
	srv.Stop()
	srv.Stop()
	// Never started.
	NewRegistrationServer(quietLogger(), AgentServerConfig{}).Stop()
}

func TestClientReRegistersAfterNotFoundWithVersion(t *testing.T) {
	pki := newTestPKI(t)
	srv := startRegistrationServer(t, pki)
	cfg := DefaultAgentClientConfig()
	cfg.ServerAddr = srv.ListenAddr()
	cfg.AgentID = "agent-x"
	cfg.Roles = []string{"antispam"}
	cfg.ListenAddr = "127.0.0.1:9"
	cfg.Version = "v9.9.9"
	cfg.HeartbeatInterval = 20 * time.Millisecond
	cfg.DialTimeout = 3 * time.Second
	cfg.TLS = pki.server
	c, err := NewAgentClient(cfg, quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer c.Stop()

	if got := srv.Registry().List(); len(got) != 1 || got[0].Version != "v9.9.9" {
		t.Fatalf("registry = %+v, want one agent with version v9.9.9", got)
	}

	// The server forgets the agent; the next heartbeat gets NotFound and the
	// client registers again.
	srv.Registry().ReapStale(0)
	deadline := time.Now().Add(10 * time.Second)
	for srv.Registry().Count() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := srv.Registry().List()
	if len(got) != 1 || got[0].ID != "agent-x" || got[0].Version != "v9.9.9" {
		t.Fatalf("registry after reap = %+v, want agent-x re-registered with its version", got)
	}
}

// An smtp agent delivers through DepositMessage, which the registration
// listener does not serve, so it is refused at registration and fails at
// startup instead of accepting mail it can only defer.
func TestRegistrationServerRefusesDepositRoles(t *testing.T) {
	pki := newTestPKI(t)
	srv := startRegistrationServer(t, pki)
	for _, roles := range [][]string{{"smtp"}, {"imap", "smtp"}} {
		cfg := DefaultAgentClientConfig()
		cfg.ServerAddr = srv.ListenAddr()
		cfg.AgentID = "agent-smtp"
		cfg.Roles = roles
		cfg.DialTimeout = 3 * time.Second
		cfg.TLS = pki.server
		c, err := NewAgentClient(cfg, quietLogger())
		if err != nil {
			t.Fatal(err)
		}
		err = c.Start(context.Background())
		c.Stop()
		if err == nil {
			t.Fatalf("roles %v: Start succeeded, want a refusal", roles)
		}
		if !strings.Contains(err.Error(), "message deposit") {
			t.Errorf("roles %v: error %q does not name the reason", roles, err)
		}
	}
	if n := len(srv.Registry().List()); n != 0 {
		t.Fatalf("registry holds %d agents, want 0", n)
	}
}
