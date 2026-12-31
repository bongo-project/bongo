package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// testdata/stable-keys.txt lists every key and type the 1.x promise covers
// (docs/compatibility.md, "Configuration keys"). Keys may be added to it when a
// release adds them. A line is never removed or changed before 2.0: a removed
// key stops a server whose file sets it.
func TestStableConfigKeysStay(t *testing.T) {
	raw, err := os.ReadFile("testdata/stable-keys.txt")
	if err != nil {
		t.Fatal(err)
	}
	current := map[string]string{}
	def := Defaults()
	for _, path := range configLeaves(t) {
		_, f, _, _, _ := resolveLeaf(path, def)
		current[path] = typeLabel(f.Type)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) < 150 {
		t.Fatalf("only %d stable keys listed", len(lines))
	}
	for _, l := range lines {
		key, typ, _ := strings.Cut(l, " ")
		if got, ok := current[key]; !ok {
			t.Errorf("stable config key %q is gone", key)
		} else if got != typ {
			t.Errorf("stable config key %q is now a %s, was a %s", key, got, typ)
		}
	}
}

// The configuration files shipped with v0.17.0, the oldest release that
// upgrades straight to 1.x, must load and validate. The compose template left
// server.trusted_proxies for the operator to fill in, and v0.17.0 refused it
// without, so the test fills it in too.
func TestV017ConfigFilesStillLoad(t *testing.T) {
	files, err := filepath.Glob("testdata/v0.17.0/*.hcl")
	if err != nil || len(files) != 2 {
		t.Fatalf("files = %v, %v; want 2", files, err)
	}
	for _, f := range files {
		t.Run(filepath.Base(f), func(t *testing.T) {
			cfg, err := LoadFromFile(f)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.SMTP.ProxyProtocol && len(cfg.Server.TrustedProxies) == 0 {
				cfg.Server.TrustedProxies = []string{"192.0.2.10"}
			}
			if err := cfg.Validate(); err != nil {
				t.Error(err)
			}
			if reflect.DeepEqual(cfg, Defaults()) {
				t.Error("the file changed nothing, so the load proves nothing")
			}
		})
	}
}
