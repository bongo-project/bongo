package agent

import (
	"testing"

	"github.com/bongo-project/bongo/internal/config"
	"github.com/bongo-project/bongo/internal/store"
	"github.com/bongo-project/bongo/internal/web/handlers"
)

// Web compose and SMTP submission must both look up the sender domain's
// disclaimer, or one path would send without it.
func TestDisclaimerPlannerWiredToComposeAndSMTP(t *testing.T) {
	ps, err := store.NewPebbleStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ps.Close() })
	a := &Agent{Config: config.Defaults(), logger: testLogger(), Store: ps, Disclaimers: store.NewDisclaimerStore(ps, nil)}

	backend, err := a.newServerSMTPBackend(nil, nil)
	if err != nil {
		t.Fatalf("newServerSMTPBackend: %v", err)
	}
	compose := handlers.NewComposeHandler(nil, nil, nil, nil, nil, testLogger())
	a.wireComposeLimits(compose)
	if backend.Disclaimers() == nil || compose.Disclaimers() == nil {
		t.Fatal("disclaimer lookup not wired")
	}

	// A node with no local storage adds nothing.
	bare := &Agent{Config: config.Defaults(), logger: testLogger()}
	b2, err := bare.newServerSMTPBackend(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if b2.Disclaimers() != nil {
		t.Fatal("a node without storage must not look up disclaimers")
	}
}
