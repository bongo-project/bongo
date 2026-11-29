package backup

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func mustResolve(t *testing.T, dir string) validatedDir {
	t.Helper()
	v, err := validateDir(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// writeFixture writes a key file and manifest the way Run would.
func writeFixture(t *testing.T, tr *tree, userID, address string, keyFile []byte, at time.Time) {
	t.Helper()
	sum := sha256.Sum256(keyFile)
	stamp := at.UTC().Format(TimestampLayout)
	if err := tr.ensureDir(usersDir+"/"+userID, true); err != nil {
		t.Fatal(err)
	}
	name := "keys-" + stamp + ".bkv"
	if err := tr.writeAtomic(usersDir+"/"+userID+"/"+name, func(w io.Writer) error { _, err := w.Write(keyFile); return err }); err != nil {
		t.Fatal(err)
	}
	m := Manifest{FormatVersion: FormatVersion, UserID: userID, Address: address, CreatedAt: at.UTC().Format(time.RFC3339Nano),
		KeyFile: name, KeyFileSHA256: hex.EncodeToString(sum[:])}
	body, _ := json.Marshal(m)
	if err := tr.writeAtomic(usersDir+"/"+userID+"/manifest-"+stamp+".json", func(w io.Writer) error { _, err := w.Write(body); return err }); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(filepath.Join(tr.dir, usersDir), 0o700)
}
