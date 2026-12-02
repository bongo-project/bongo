package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bongo-project/bongo/internal/i18n"
)

// detailGate reports bytes and inodes apart, as diskspace.Monitor does.
type detailGate struct{ bytes, inodes bool }

func (g *detailGate) Low() bool       { return g.bytes || g.inodes }
func (g *detailGate) LowBytes() bool  { return g.bytes }
func (g *detailGate) LowInodes() bool { return g.inodes }

func TestDashboardInodeBanner(t *testing.T) {
	bytesBanner := i18n.T("en", "admin.storageLowBanner")
	inodeBanner := i18n.T("en", "admin.storageLowInodesBanner")
	tests := []struct {
		name      string
		gate      storageGate
		wantBytes bool
		wantInode bool
	}{
		{"inodes only", &detailGate{inodes: true}, false, true},
		{"bytes only", &detailGate{bytes: true}, true, false},
		{"both", &detailGate{bytes: true, inodes: true}, true, true},
		{"neither", &detailGate{}, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newAdminScopeTestEnv(t)
			env.h.SetStorageGate(tt.gate)
			r := httptest.NewRequest(http.MethodGet, "/admin", nil)
			r = withGlobalAdmin(r, env.globalAdminID)
			w := httptest.NewRecorder()
			env.h.Dashboard(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d", w.Code)
			}
			body := w.Body.String()
			if got := strings.Contains(body, bytesBanner); got != tt.wantBytes {
				t.Errorf("bytes banner = %v, want %v", got, tt.wantBytes)
			}
			if got := strings.Contains(body, inodeBanner); got != tt.wantInode {
				t.Errorf("inode banner = %v, want %v", got, tt.wantInode)
			}
		})
	}
}
