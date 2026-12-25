package pop3

import (
	"bufio"
	"bytes"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bongo-project/bongo/internal/membudget"
	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func memorySession(t *testing.T, conn net.Conn, raw []byte) *session {
	t.Helper()
	bs, err := store.NewBlobStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hash, err := bs.Put(raw)
	if err != nil {
		t.Fatal(err)
	}
	s := newSession(conn, nil, nil, nil, bs, nil, false, false, nil, slog.New(slog.DiscardHandler))
	s.authenticated, s.userID = true, "u1"
	s.memory = membudget.New(10<<20, 10<<20)
	s.messages = []popMsg{{uid: 1, meta: &bongov1.MailMeta{RawMessage: &bongov1.BlobRef{Hash: hash, Size: int64(len(raw))}}}}
	return s
}

// A client that stops reading is dropped after a minute, and its memory freed.
func TestStalledDownloadIsDropped(t *testing.T) {
	raw := []byte("Subject: x\r\n\r\n" + strings.Repeat("line\r\n", 100_000))
	synctest.Test(t, func(t *testing.T) {
		server, client := net.Pipe()
		defer client.Close()
		s := memorySession(t, server, raw)
		start := time.Now()
		done := make(chan struct{})
		go func() { s.handleRetr("1"); close(done) }()
		if _, err := io.ReadFull(client, make([]byte, 100)); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if s.memory.Used() != int64(len(raw)) {
			t.Errorf("%d bytes held during the transfer, want %d", s.memory.Used(), len(raw))
		}
		<-done
		if d := time.Since(start); d > 2*writeTimeout {
			t.Errorf("dropped after %v", d)
		}
		if s.memory.Used() != 0 {
			t.Errorf("%d bytes still held", s.memory.Used())
		}
	})
}

// A slow client that keeps reading gets all of it.
func TestSlowDownloadCompletes(t *testing.T) {
	raw := []byte("Subject: x\r\n\r\n" + strings.Repeat("line\r\n", 50_000))
	synctest.Test(t, func(t *testing.T) {
		server, client := net.Pipe()
		defer client.Close()
		s := memorySession(t, server, raw)
		go func() { s.handleRetr("1"); server.Close() }()
		var got bytes.Buffer
		buf := make([]byte, 32<<10)
		for {
			time.Sleep(writeTimeout / 20)
			n, err := client.Read(buf)
			got.Write(buf[:n])
			if err != nil {
				break
			}
		}
		if !bytes.HasSuffix(got.Bytes(), []byte("line\r\n.\r\n")) || got.Len() < len(raw) {
			t.Errorf("got %d of %d bytes", got.Len(), len(raw))
		}
	})
}

func TestDownloadRefusedWhenMemoryIsTaken(t *testing.T) {
	raw := []byte("Subject: x\r\n\r\nbody\r\n")
	synctest.Test(t, func(t *testing.T) {
		server, client := net.Pipe()
		defer client.Close()
		s := memorySession(t, server, raw)
		s.memory.TryAcquire("u1", 10<<20)
		r := bufio.NewReader(client)
		for _, retrieve := range []func(){func() { s.handleRetr("1") }, func() { s.handleTop("1 0") }} {
			go retrieve()
			if line, _ := r.ReadString('\n'); !strings.HasPrefix(line, "-ERR [SYS/TEMP]") {
				t.Errorf("answer = %q", line)
			}
			synctest.Wait()
		}
	})
}
