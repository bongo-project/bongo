package handlers

import (
	"bufio"
	"cmp"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bongo-project/bongo/internal/web/middleware"
)

// logStreamHandlerWithGlobalScope wraps h.LogStream in a global-admin scope context
// so the scope check passes in direct httptest.Server tests.
func logStreamHandlerWithGlobalScope(h *AdminHandler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := middleware.WithAdminScopeContext(r.Context(), middleware.AdminScope{Global: true})
		h.LogStream(w, r.WithContext(ctx))
	})
}

func TestLogStreamSendsInitialConnectedMessage(t *testing.T) {
	sink := NewLogSink()
	h := NewAdminHandler(nil, nil, nil, nil, discardLogger())
	h.SetLogSink(sink)

	srv := httptest.NewServer(logStreamHandlerWithGlobalScope(h))
	defer srv.Close()

	resp, err := srv.Client().Get(srv.URL + "?level=info")
	if err != nil {
		t.Fatalf("opening log stream: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}

	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil {
		t.Fatalf("reading initial stream line: %v", err)
	}
	if !strings.Contains(line, "Log stream connected") {
		t.Fatalf("initial line = %q, want connected message", line)
	}
}

func TestLogStreamFiltersLevelsCaseInsensitively(t *testing.T) {
	sink := NewLogSink()
	h := NewAdminHandler(nil, nil, nil, nil, discardLogger())
	h.SetLogSink(sink)

	srv := httptest.NewServer(logStreamHandlerWithGlobalScope(h))
	defer srv.Close()

	resp, err := srv.Client().Get(srv.URL + "?level=info&component=web")
	if err != nil {
		t.Fatalf("opening log stream: %v", err)
	}
	defer resp.Body.Close()

	reader := bufio.NewReader(resp.Body)
	if _, err := reader.ReadString('\n'); err != nil {
		t.Fatalf("reading initial stream line: %v", err)
	}
	if _, err := reader.ReadString('\n'); err != nil {
		t.Fatalf("reading initial stream separator: %v", err)
	}

	sink.Emit(LogEntry{
		Time:      time.Date(2026, 7, 5, 9, 30, 0, 0, time.UTC),
		Level:     "INFO",
		Component: "web",
		Message:   "case-insensitive filter passed",
	})

	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("reading emitted stream line: %v", err)
	}
	if !strings.Contains(line, "case-insensitive filter passed") {
		t.Fatalf("emitted line = %q, want filtered log entry", line)
	}
}

// readLogStream opens the stream and returns its text up to and including the
// line that contains until.
func readLogStream(t *testing.T, sink *LogSink, query, lastEventID, until string) string {
	t.Helper()
	h := NewAdminHandler(nil, nil, nil, nil, discardLogger())
	h.SetLogSink(sink)
	srv := httptest.NewServer(logStreamHandlerWithGlobalScope(h))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel) // runs before srv.Close, which waits for the stream
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("opening log stream: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	var got strings.Builder
	reader := bufio.NewReader(resp.Body)
	for {
		line, err := reader.ReadString('\n')
		got.WriteString(line)
		if err != nil {
			t.Fatalf("stream ended before %q: %v\n%s", until, err, got.String())
		}
		if strings.Contains(line, until) {
			return got.String()
		}
	}
}

func TestLogStreamLevelMeansExactlyThatLevel(t *testing.T) {
	for _, tt := range []struct {
		level string
		want  []string
		not   []string
	}{
		{"", []string{"a-debug", "a-info", "a-warn", "a-error"}, nil},
		{"debug", []string{"a-debug"}, []string{"a-info", "a-warn", "a-error"}},
		{"info", []string{"a-info"}, []string{"a-debug", "a-warn", "a-error"}},
		{"warn", []string{"a-warn"}, []string{"a-debug", "a-info", "a-error"}},
		{"error", []string{"a-error"}, []string{"a-debug", "a-info", "a-warn"}},
	} {
		t.Run("level "+tt.level, func(t *testing.T) {
			sink := NewLogSink()
			for _, l := range []string{"DEBUG", "INFO", "WARN", "ERROR"} {
				sink.Emit(LogEntry{Level: l, Component: "smtp", Message: "a-" + strings.ToLower(l)})
			}
			last := cmp.Or(strings.ToUpper(tt.level), "ERROR")
			sink.Emit(LogEntry{Level: last, Component: "smtp", Message: "a-end"})
			got := readLogStream(t, sink, "?level="+tt.level, "", "a-end")
			for _, w := range tt.want {
				if !strings.Contains(got, w) {
					t.Errorf("missing %q in\n%s", w, got)
				}
			}
			for _, n := range tt.not {
				if strings.Contains(got, n) {
					t.Errorf("unexpected %q in\n%s", n, got)
				}
			}
		})
	}
}

func TestLogStreamReconnectSendsOnlyUnseenEntries(t *testing.T) {
	sink := NewLogSink()
	sink.Emit(LogEntry{Level: "INFO", Component: "web", Message: "seen"})
	recent, ch := sink.Subscribe(0)
	sink.Unsubscribe(ch)
	sink.Emit(LogEntry{Level: "INFO", Component: "web", Message: "unseen"})

	got := readLogStream(t, sink, "", strconv.FormatInt(recent[0].ID, 10), ": unseen")
	if strings.Contains(got, ": seen") {
		t.Errorf("an entry the browser already has was sent again:\n%s", got)
	}
}

func TestLogStreamKeepsAnEntryOnOneLine(t *testing.T) {
	sink := NewLogSink()
	sink.Emit(LogEntry{Level: "INFO", Component: "web", Message: "one\n\ndata: forged"})
	readLogStream(t, sink, "", "", "one  data: forged")
}

func TestLogStreamSendsHeartbeat(t *testing.T) {
	old := logHeartbeat
	logHeartbeat = 10 * time.Millisecond
	t.Cleanup(func() { logHeartbeat = old })
	readLogStream(t, NewLogSink(), "", "", ": heartbeat")
}

func TestLogSinkKeepsTheNewestEntries(t *testing.T) {
	sink := NewLogSink()
	for i := range logHistory + 5 {
		sink.Emit(LogEntry{Message: strconv.Itoa(i)})
	}
	recent, ch := sink.Subscribe(0)
	defer sink.Unsubscribe(ch)
	if len(recent) != logHistory || recent[0].Message != "5" || recent[logHistory-1].Message != strconv.Itoa(logHistory+4) {
		t.Fatalf("kept %d entries, from %q to %q", len(recent), recent[0].Message, recent[len(recent)-1].Message)
	}
}
