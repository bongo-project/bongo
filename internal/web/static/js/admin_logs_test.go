package js_test

import (
	"strings"
	"testing"
)

// The log stream opens only on request: opening the page or changing a filter
// must not start it.
func TestAdminLogsConnectOnlyOnRequest(t *testing.T) {
	js := readJS(t, "bongo.js")
	if body := funcBody(t, js, "initAdminLogViewer"); strings.Contains(body, "connectAdminLogs") {
		t.Error("initAdminLogViewer must not open the log stream")
	} else if !strings.Contains(body, "refilterAdminLogs") {
		t.Error("the filters must use refilterAdminLogs")
	}
	if body := funcBody(t, js, "refilterAdminLogs"); !strings.Contains(body, "if (source && source.readyState !== EventSource.CLOSED) connectAdminLogs();") {
		t.Error("refilterAdminLogs must reconnect only a stream that is open")
	}
}
