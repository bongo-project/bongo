package agent

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/bongo-project/bongo/internal/config"
)

// storage.compress_blobs reaches the agent's blob store: the setting decides
// how a new blob is stored, and a message reads back identical either way.
func TestAgentAppliesCompressBlobs(t *testing.T) {
	data := []byte(strings.Repeat("Subject: a repeated header line of mail text\r\n", 3000))
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{false: "off", true: "on"}[on], func(t *testing.T) {
			cfg := config.Defaults()
			cfg.Server.Role = "dev"
			cfg.SMTP.Enabled = false
			cfg.Storage.DataDir = t.TempDir()
			cfg.Storage.CompressBlobs = on
			isolatePorts(t, cfg)
			a, err := NewAgent(cfg, testLogger())
			if err != nil {
				t.Fatalf("NewAgent: %v", err)
			}
			defer func() {
				if err := a.Shutdown(); err != nil {
					t.Errorf("Shutdown: %v", err)
				}
			}()

			hash, err := a.Blobs.Put(data)
			if err != nil {
				t.Fatal(err)
			}
			_, disk, err := a.Blobs.Stat(hash)
			if err != nil {
				t.Fatal(err)
			}
			if stored := disk < int64(len(data)); stored != on {
				t.Errorf("compress_blobs=%v but the blob takes %d bytes of %d raw", on, disk, len(data))
			}
			if n, err := a.Blobs.Size(hash); err != nil || n != int64(len(data)) {
				t.Errorf("Size = %d, %v; want the raw %d", n, err, len(data))
			}
			rc, err := a.Blobs.Get(hash)
			if err != nil {
				t.Fatal(err)
			}
			defer rc.Close()
			got, err := io.ReadAll(rc)
			if err != nil || !bytes.Equal(got, data) {
				t.Errorf("read back %d bytes, %v", len(got), err)
			}
		})
	}
}
