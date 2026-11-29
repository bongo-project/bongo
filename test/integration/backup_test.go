//go:build integration

package integration

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bongo-project/bongo/internal/backup"
	"github.com/bongo-project/bongo/internal/security"
)

func postSigned(t *testing.T, url string, payload any, sign bool) (int, []byte) {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if sign {
		security.SignInternalRequest(req, []byte(internalRoutesSecret))
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

// TestBackupThroughControlListener drives the production wiring: a signed
// request backs an account up and a search reads the backup, an unsigned one
// is refused, and the public listener has no such route.
func TestBackupThroughControlListener(t *testing.T) {
	ag := startInternalRoutesAgent(t, "dev")
	defer ag.cancel()

	status, body := postSigned(t, ag.controlURL+"/internal/user/create",
		map[string]any{"email": "carol@example.com", "password": "correct-horse-battery-1"}, true)
	if status != http.StatusCreated {
		t.Fatalf("create user: %d %s", status, body)
	}

	dir := filepath.Join(t.TempDir(), "bk")
	req := map[string]any{"address": "carol@example.com", "dir": dir}

	if got, _ := postSigned(t, ag.controlURL+"/internal/backup/user", req, false); got != http.StatusUnauthorized {
		t.Errorf("unsigned backup = %d, want 401", got)
	}
	if got, _ := postSigned(t, ag.webURL+"/internal/backup/user", req, true); got != http.StatusNotFound {
		t.Errorf("backup on the public listener = %d, want 404", got)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Fatal("a refused request created the directory")
	}

	status, body = postSigned(t, ag.controlURL+"/internal/backup/user", req, true)
	if status != http.StatusOK {
		t.Fatalf("backup: %d %s", status, body)
	}
	var m backup.Manifest
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	if m.Address != "carol@example.com" || m.KeyCount == 0 {
		t.Fatalf("manifest: %+v", m)
	}
	if _, err := os.Stat(filepath.Join(dir, "users", m.UserID, m.KeyFile)); err != nil {
		t.Fatal(err)
	}

	status, body = postSigned(t, ag.controlURL+"/internal/backup/search",
		map[string]any{"dir": dir, "user": "carol@example.com"}, true)
	if status != http.StatusOK {
		t.Fatalf("search: %d %s", status, body)
	}
	var res backup.SearchResult
	if err := json.Unmarshal(body, &res); err != nil || res.UserID != m.UserID {
		t.Fatalf("search result: %v %s", err, body)
	}

	if got, _ := postSigned(t, ag.controlURL+"/internal/backup/user",
		map[string]any{"address": "nobody@example.com", "dir": dir}, true); got != http.StatusNotFound {
		t.Errorf("unknown account = %d, want 404", got)
	}
	if got, _ := postSigned(t, ag.controlURL+"/internal/backup/user",
		map[string]any{"address": "carol@example.com", "dir": "relative/dir"}, true); got != http.StatusBadRequest {
		t.Errorf("relative dir = %d, want 400", got)
	}
}
