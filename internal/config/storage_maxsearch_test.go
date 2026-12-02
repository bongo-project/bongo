package config

import (
	"os"
	"strings"
	"testing"
)

func TestValidateStorageMaxOpenSearchIndexes(t *testing.T) {
	if got := Defaults().Storage.MaxOpenSearchIndexes; got != 128 {
		t.Fatalf("default = %d, want 128", got)
	}
	tests := []struct {
		name    string
		n       int
		wantErr bool
	}{
		{"default", 128, false},
		{"lower bound", 1, false},
		{"upper bound", maxOpenSearchIndexesLimit, false},
		{"zero", 0, true},
		{"negative", -1, true},
		{"over bound", maxOpenSearchIndexesLimit + 1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Defaults()
			cfg.Server.Role = "dev"
			cfg.Storage.MaxOpenSearchIndexes = tt.n
			err := cfg.Validate()
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "storage.max_open_search_indexes") {
					t.Fatalf("Validate() = %v, want storage.max_open_search_indexes error", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Validate() = %v", err)
			}
		})
	}
}

func TestStorageMaxOpenSearchIndexesLoads(t *testing.T) {
	const base = `
server {
  role = "dev"
}
cluster {
  raft {}
  gossip {}
  tls {}
}
smtp {
  tls {}
  limits {}
  relay {}
  dkim {}
}
imap {}
pop3 {}
web {
  tls {}
}
caldav {}
antispam {
  builtin {
    enabled = true
  }
  rspamd {
    enabled = false
  }
}
antivirus {
  clamav {}
}
pipeline {}
telemetry {
  prometheus {}
  log {}
}
`
	tests := []struct {
		name    string
		storage string
		want    int
	}{
		{"key absent keeps default", "storage {\n pebble {}\n}\n", 128},
		{"explicit value", "storage {\n max_open_search_indexes = 512\n pebble {}\n}\n", 512},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := t.TempDir() + "/config.hcl"
			if err := os.WriteFile(path, []byte(base+tt.storage), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadFromFile(path)
			if err != nil {
				t.Fatalf("LoadFromFile: %v", err)
			}
			if cfg.Storage.MaxOpenSearchIndexes != tt.want {
				t.Errorf("MaxOpenSearchIndexes = %d, want %d", cfg.Storage.MaxOpenSearchIndexes, tt.want)
			}
		})
	}
}
