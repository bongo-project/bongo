package config

import (
	"os"
	"testing"
)

func TestStorageCompressBlobsDefaultAndLoad(t *testing.T) {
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
	if Defaults().Storage.CompressBlobs {
		t.Error("Defaults().Storage.CompressBlobs = true, want false until the fetch-latency budget is met")
	}
	tests := []struct {
		name    string
		storage string
		want    bool
	}{
		{"key absent keeps the default", "storage {\n pebble {}\n}\n", false},
		{"explicit off", "storage {\n compress_blobs = false\n pebble {}\n}\n", false},
		{"explicit on", "storage {\n compress_blobs = true\n pebble {}\n}\n", true},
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
			if err := cfg.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
			if cfg.Storage.CompressBlobs != tt.want {
				t.Errorf("CompressBlobs = %v, want %v", cfg.Storage.CompressBlobs, tt.want)
			}
		})
	}
}
