package templates

import (
	"bytes"
	"strings"
	"testing"
)

func TestExportPageSidebarFormAndList(t *testing.T) {
	ctx, token := csrfRenderCtx(t)
	id := strings.Repeat("a", 32)
	d := ExportPageData{
		Email: "u@example.com",
		Exports: []ExportView{
			{ID: id, Status: "ready", Created: "2026-11-29 12:00 UTC", Expires: "2026-11-30 12:00 UTC", Size: "1.0 KiB", Download: "/settings/export/" + id + "/download"},
			{ID: strings.Repeat("b", 32), Status: "building", Created: "2026-11-29 12:01 UTC"},
			{ID: strings.Repeat("c", 32), Status: "failed", Created: "2026-11-29 12:02 UTC", Download: "/must/not/show"},
		},
	}
	var buf bytes.Buffer
	if err := ExportPage(d).Render(ctx, &buf); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	i := strings.Index(out, `href="/settings/export"`)
	if i < 0 || !strings.Contains(out[i:i+200], "active") {
		t.Error("the export sidebar entry is missing or not active")
	}
	if !strings.Contains(out, `action="/settings/export"`) || !strings.Contains(out, `name="_csrf" value="`+token+`"`) {
		t.Error("the start form lacks its action or CSRF token")
	}
	if !strings.Contains(out, `href="/settings/export/`+id+`/download"`) {
		t.Error("a ready export has no download link")
	}
	if strings.Contains(out, "/must/not/show") {
		t.Error("a failed export shows a download link")
	}

	var off bytes.Buffer
	if err := ExportPage(ExportPageData{Email: "u@example.com", Unavailable: true}).Render(ctx, &off); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(off.String(), `action="/settings/export"`) {
		t.Error("the start form is offered when export is unavailable")
	}
}

func TestExportStatusKey(t *testing.T) {
	tests := map[string]string{
		"ready": "export.status.ready", "failed": "export.status.failed",
		"building": "export.status.building", "": "export.status.building", "../x": "export.status.building",
	}
	for in, want := range tests {
		if got := exportStatusKey(in); got != want {
			t.Errorf("exportStatusKey(%q) = %q, want %q", in, got, want)
		}
	}
}
