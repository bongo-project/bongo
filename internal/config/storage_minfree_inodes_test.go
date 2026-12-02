package config

import (
	"strings"
	"testing"
)

func TestValidateStorageMinFreeInodes(t *testing.T) {
	tests := []struct {
		name    string
		n       int64
		wantErr bool
	}{
		{"default", 100000, false},
		{"zero disables", 0, false},
		{"upper bound", maxMinFreeInodes, false},
		{"negative", -1, true},
		{"over bound", maxMinFreeInodes + 1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Defaults()
			cfg.Server.Role = "dev"
			cfg.Storage.MinFreeInodes = int(tt.n)
			err := cfg.Validate()
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "storage.min_free_inodes") {
					t.Fatalf("Validate() = %v, want storage.min_free_inodes error", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Validate() = %v", err)
			}
		})
	}
}

func TestMinFreeInodesDefaultAndCount(t *testing.T) {
	if got := Defaults().Storage.MinFreeInodes; got != 100000 {
		t.Fatalf("default MinFreeInodes = %d, want 100000", got)
	}
	s := StorageConfig{MinFreeInodes: 7}
	if s.MinFreeInodeCount() != 7 {
		t.Errorf("MinFreeInodeCount() = %d", s.MinFreeInodeCount())
	}
	s.MinFreeInodes = 0
	if s.MinFreeInodeCount() != 0 {
		t.Errorf("zero must stay zero, got %d", s.MinFreeInodeCount())
	}
}
