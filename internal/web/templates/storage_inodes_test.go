package templates

import (
	"strings"
	"testing"
)

func TestAdminDashboardInodeBanner(t *testing.T) {
	bytes := translated("admin.storageLowBanner")
	inodes := translated("admin.storageLowInodesBanner")
	if inodes == "admin.storageLowInodesBanner" || inodes == "" {
		t.Fatal("inode banner has no translation")
	}
	tests := []struct {
		name      string
		health    SystemHealth
		wantBytes bool
		wantInode bool
	}{
		{"neither", SystemHealth{}, false, false},
		{"bytes only", SystemHealth{StorageLow: true}, true, false},
		{"inodes only", SystemHealth{StorageLowInodes: true}, false, true},
		{"both", SystemHealth{StorageLow: true, StorageLowInodes: true}, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			html := renderAdmin(t, AdminDashboard(tt.health, "a@example.com", false, ""))
			if got := strings.Contains(html, bytes); got != tt.wantBytes {
				t.Errorf("bytes banner = %v, want %v", got, tt.wantBytes)
			}
			if got := strings.Contains(html, inodes); got != tt.wantInode {
				t.Errorf("inode banner = %v, want %v", got, tt.wantInode)
			}
		})
	}
}

func TestAdminDashboardBlobStatsKnown(t *testing.T) {
	unknown := renderAdmin(t, AdminDashboard(SystemHealth{BlobCount: 7, BlobSize: 2048}, "a@example.com", false, ""))
	if strings.Contains(unknown, "7 (") {
		t.Error("blob figures shown before the counters were seeded")
	}
	if !strings.Contains(unknown, "—") {
		t.Error("unseeded blob stats do not show an em dash")
	}
	known := renderAdmin(t, AdminDashboard(SystemHealth{BlobCount: 7, BlobSize: 2048, BlobStatsKnown: true}, "a@example.com", false, ""))
	if !strings.Contains(known, "7 (") {
		t.Error("seeded blob stats not shown")
	}
}
