package agent

import (
	"slices"
	"strings"
	"testing"

	"github.com/spf13/viper"
)

func TestPendingRestartKeys(t *testing.T) {
	t.Run("no reloader", func(t *testing.T) {
		a := &Agent{}
		keys, have, err := a.PendingRestartKeys()
		if keys != nil || have || err != nil {
			t.Errorf("got %v %v %v, want nil false nil", keys, have, err)
		}
	})

	t.Run("unchanged file", func(t *testing.T) {
		f := newReloadFixture(t, defaultConf(), nil)
		keys, have, err := f.a.PendingRestartKeys()
		if err != nil || !have || len(keys) != 0 {
			t.Errorf("got %v %v %v, want empty true nil", keys, have, err)
		}
	})

	t.Run("restart key changed on disk", func(t *testing.T) {
		f := newReloadFixture(t, defaultConf(), nil)
		body := strings.Replace(defaultConf().render(f.socket), "port     = 1143", "port     = 1144", 1)
		f.writeRaw(body)
		keys, have, err := f.a.PendingRestartKeys()
		if err != nil || !have || !slices.Equal(keys, []string{"imap.port"}) {
			t.Errorf("got %v %v %v, want [imap.port]", keys, have, err)
		}
		// A reload does not clear it: restart keys never move in the baseline.
		if err := f.reload(); err != nil {
			t.Fatal(err)
		}
		keys, _, _ = f.a.PendingRestartKeys()
		if !slices.Equal(keys, []string{"imap.port"}) {
			t.Errorf("after reload got %v, want [imap.port]", keys)
		}
		if f.a.Config.IMAP.Port != 1143 {
			t.Error("running config mutated")
		}
	})

	t.Run("hot key only", func(t *testing.T) {
		f := newReloadFixture(t, defaultConf(), nil)
		c := defaultConf()
		c.Level = "debug"
		f.write(c)
		keys, _, err := f.a.PendingRestartKeys()
		if err != nil || len(keys) != 0 {
			t.Errorf("got %v %v, want empty", keys, err)
		}
	})

	t.Run("key shadowed by an override", func(t *testing.T) {
		f := newReloadFixture(t, defaultConf(), func(v *viper.Viper) { v.Set("bind", "127.0.0.2") })
		if f.a.Config.Server.BindAddr != "127.0.0.2" {
			t.Fatalf("fixture precondition: override not applied (%q)", f.a.Config.Server.BindAddr)
		}
		body := strings.Replace(defaultConf().render(f.socket), `bind_addr = "127.0.0.1"`, `bind_addr = "127.0.0.3"`, 1)
		f.writeRaw(body)
		keys, _, err := f.a.PendingRestartKeys()
		if err != nil || len(keys) != 0 {
			t.Errorf("got %v %v, want empty", keys, err)
		}
	})

	t.Run("unparseable file", func(t *testing.T) {
		f := newReloadFixture(t, defaultConf(), nil)
		const secret = "super-secret-token-value"
		f.writeRaw("server {\n  role = \"" + secret + "\n")
		keys, have, err := f.a.PendingRestartKeys()
		if err == nil || !have || keys != nil {
			t.Fatalf("got %v %v %v, want error", keys, have, err)
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(f.logs.String(), secret) {
			t.Error("file content leaked into the error or the log")
		}
	})
}
