package handlers

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bongo-project/bongo/internal/journal"
)

type recordingJournaler struct{ calls []journal.Message }

func (r *recordingJournaler) Journal(_ context.Context, m journal.Message) error {
	r.calls = append(r.calls, m)
	return nil
}

// The journal copy of a web send is the message as it left the server, after
// the disclaimer, also when the message is stored split because of a large
// attachment.
func TestComposeJournalCarriesTheDisclaimedMessage(t *testing.T) {
	for _, split := range []bool{false, true} {
		name := "whole"
		if split {
			name = "split"
		}
		t.Run(name, func(t *testing.T) {
			env, uid, email := newPipelineEnv(t)
			enableDisclaimer(t, env, false)
			j := &recordingJournaler{}
			env.handler.SetJournaler(j)

			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			_ = mw.WriteField("send_id", sendID())
			_ = mw.WriteField("to", "bob@example.com, ext@external.example")
			_ = mw.WriteField("subject", "s")
			_ = mw.WriteField("body", "hello there")
			if split {
				env.handler.SetAttachmentDedup(1024)
				fw, err := mw.CreateFormFile("attachments", "doc.bin")
				if err != nil {
					t.Fatal(err)
				}
				_, _ = fw.Write(bytes.Repeat([]byte("ATTACHMENT-PAYLOAD-"), 500))
			}
			_ = mw.Close()
			req := httptest.NewRequest(http.MethodPost, "/compose/send", &buf)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			req = withUserContext(req, uid, email)
			w := httptest.NewRecorder()
			env.handler.Send(w, req)
			if w.Code != http.StatusSeeOther {
				t.Fatalf("status=%d: %s", w.Code, w.Body.String())
			}
			if len(j.calls) != 1 {
				t.Fatalf("journal calls = %d, want 1", len(j.calls))
			}
			got := blobText(t, env, j.calls[0].BlobHash)
			if !strings.Contains(got, discMarker) {
				t.Errorf("journal copy lacks the disclaimer:\n%.600s", got)
			}
			if split && !strings.Contains(got, "ATTACHMENT-PAYLOAD-") && !strings.Contains(got, "QVRUQUNITUVOVC1QQVlMT0FELU") {
				t.Errorf("journal copy is not the whole message:\n%.600s", got)
			}
		})
	}
}
