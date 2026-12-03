package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bongo-project/bongo/internal/config"
)

func TestBenchHCLOptions(t *testing.T) {
	tests := []struct {
		name         string
		opts         benchHCLOptions
		wantCompress string
		wantKeyText  bool
		wantPOP3     bool
	}{
		{"default writes neither key", benchHCLOptions{}, "", false, false},
		{"compression on", benchHCLOptions{CompressBlobs: "true"}, "true", true, false},
		{"compression off", benchHCLOptions{CompressBlobs: "false"}, "false", true, false},
		{"pop3 on", benchHCLOptions{POP3: true}, "", false, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cert, key, err := writeBenchCert(dir)
			if err != nil {
				t.Fatal(err)
			}
			p, err := pickPorts()
			if err != nil {
				t.Fatal(err)
			}
			src := benchHCL(filepath.Join(dir, "data"), cert, key, p, tc.opts)
			if got := strings.Contains(src, "compress_blobs"); got != tc.wantKeyText {
				t.Errorf("compress_blobs written = %v, want %v", got, tc.wantKeyText)
			}
			path := filepath.Join(dir, "bongo.hcl")
			if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("BONGO_WEB_SESSION_SECRET", "0123456789abcdef0123456789abcdef0123456789a=")
			cfg, _, err := config.LoadFile(path)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if err := cfg.Validate(); err != nil {
				t.Fatalf("validate: %v", err)
			}
			switch tc.wantCompress {
			case "true":
				if !cfg.Storage.CompressBlobs {
					t.Error("storage.compress_blobs not on")
				}
			case "false":
				if cfg.Storage.CompressBlobs {
					t.Error("storage.compress_blobs not off")
				}
			}
			if cfg.POP3.Enabled != tc.wantPOP3 {
				t.Errorf("pop3 enabled = %v, want %v", cfg.POP3.Enabled, tc.wantPOP3)
			}
			if tc.wantPOP3 && (cfg.POP3.Port != p.POP3 || cfg.POP3.PortTLS != p.POP3TLS) {
				t.Errorf("pop3 ports = %d, %d; want %d, %d", cfg.POP3.Port, cfg.POP3.PortTLS, p.POP3, p.POP3TLS)
			}
		})
	}
}

func TestPickPortsAreDistinct(t *testing.T) {
	p, err := pickPorts()
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int]bool{}
	for _, port := range p.all() {
		if port == 0 || seen[port] {
			t.Fatalf("ports %v: zero or repeated", p.all())
		}
		seen[port] = true
	}
	if len(seen) != 11 {
		t.Errorf("%d ports, want 11", len(seen))
	}
}
