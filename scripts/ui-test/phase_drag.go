package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// phaseDrag drags messages onto a sidebar folder with the mouse: one, several
// ticked ones, and one while the server cannot be reached. It leaves the
// messages it moves in the folder it used.
func phaseDrag(c *checker, page *rod.Page) {
	fmt.Println("\n--- Drag and drop ---")
	const rows = ".msg-row[data-uid]"

	// The sidebar hides folders on a narrow window.
	_ = page.SetViewport(&proto.EmulationSetDeviceMetricsOverride{Width: 1400, Height: 900, DeviceScaleFactor: 1})
	defer func() { _ = page.SetViewport(nil) }()

	// moves returns the number of messages in each move request since the last
	// call, e.g. "1" or "1 1".
	moves := func() string {
		return evalPage(page, `(() => { const m = window.uiTestMoves.join(' '); window.uiTestMoves = []; return m; })()`)
	}
	open := func() int {
		_ = nav(page, "/mail/INBOX")
		waitStable(page)
		evalPage(page, `(() => {
			window.uiTestMoves = [];
			const send = window.fetch;
			window.fetch = function(input, init) {
				const body = init && init.body;
				if (body instanceof URLSearchParams && body.get('action') === 'move') window.uiTestMoves.push(body.getAll('uids').length);
				return send.apply(this, arguments);
			};
		})()`)
		return countEls(page, rows)
	}
	before := open()
	if before < 5 {
		c.check("Drag", "the inbox has five messages to drag", fmt.Errorf("found %d", before))
		return
	}

	// Swap the list a few times first: listeners that pile up show here.
	for range 3 {
		evalPage(page, `htmx.trigger(document.body, 'htmx:afterSettle')`)
		evalPage(page, `initDragDrop()`)
	}

	// A section of the sidebar can be closed: take a folder that is on screen.
	target := evalPage(page, `[...document.querySelectorAll('[data-folder]')].find(e => e.offsetHeight > 0 && !['INBOX', 'Junk'].includes(e.dataset.folder))?.dataset.folder || ''`)
	drag := func(row int) {
		err := dragTo(page, fmt.Sprintf("document.querySelectorAll(%q)[%d]", rows, row),
			fmt.Sprintf("document.querySelector('[data-folder=%q]')", target))
		if err != nil {
			c.check("Drag", "drag a message", err)
		}
		waitStable(page)
	}
	check := func(name, wantMoves string, wantRows int) {
		m, left := moves(), countEls(page, rows)
		var err error
		if m != wantMoves || left != wantRows {
			err = fmt.Errorf("messages in each request: %q, %d rows left; want %q and %d", m, left, wantMoves, wantRows)
		}
		c.check("Drag", name, err)
	}

	drag(0)
	check("one message moves with one request", "1", before-1)

	for i := range 2 {
		evalPage(page, `document.querySelectorAll('`+rows+` input[type=checkbox]')[`+strconv.Itoa(i)+`].click()`)
	}
	drag(1)
	check("a ticked message takes the other ticked one along", "2", before-3)

	evalPage(page, `document.querySelectorAll('`+rows+` input[type=checkbox]')[0].click()`)
	drag(1)
	check("a message that is not ticked moves alone", "1", before-4)

	open()
	_ = proto.NetworkEnable{}.Call(page) // without it the next call does nothing
	_ = proto.NetworkEmulateNetworkConditions{Offline: true, DownloadThroughput: -1, UploadThroughput: -1}.Call(page)
	left := countEls(page, rows)
	drag(0)
	msg := evalPage(page, `document.getElementById('client-status')?.innerText || ''`)
	var err error
	if got := countEls(page, rows); strings.TrimSpace(msg) == "" || got != left {
		err = fmt.Errorf("message %q, %d rows, want a message and %d rows", msg, got, left)
	}
	c.check("Drag", "a move that fails says so and leaves the list", err)
	_ = proto.NetworkEmulateNetworkConditions{DownloadThroughput: -1, UploadThroughput: -1}.Call(page)
	open()
}

// dragTo drags the element from onto the element to, both JS expressions, with
// real mouse events. The browser hands the drag over instead of starting one
// in the operating system.
func dragTo(page *rod.Page, from, to string) error {
	centre := func(js string) (x, y float64, err error) {
		s := evalPage(page, `(() => { const e = `+js+`; e.scrollIntoView({block:'nearest'}); const r = e.getBoundingClientRect(); return (r.left + r.width / 2) + ' ' + (r.top + r.height / 2); })()`)
		if _, err = fmt.Sscan(s, &x, &y); err != nil {
			err = fmt.Errorf("no position for %s: %w", js, err)
		}
		return x, y, err
	}
	fx, fy, err := centre(from)
	if err != nil {
		return err
	}
	tx, ty, err := centre(to)
	if err != nil {
		return err
	}
	if err := (proto.InputSetInterceptDrags{Enabled: true}).Call(page); err != nil {
		return err
	}
	defer func() { _ = proto.InputSetInterceptDrags{}.Call(page) }()
	p := page.Timeout(elTimeout)
	defer p.CancelTimeout()
	var started proto.InputDragIntercepted
	wait := p.WaitEvent(&started)

	mouse := func(t proto.InputDispatchMouseEventType, x, y float64) error {
		one := 1
		return proto.InputDispatchMouseEvent{Type: t, X: x, Y: y, Button: proto.InputMouseButtonLeft, Buttons: &one, ClickCount: 1}.Call(page)
	}
	if err := mouse(proto.InputDispatchMouseEventTypeMousePressed, fx, fy); err != nil {
		return err
	}
	for i := 1.0; i <= 4; i++ {
		if err := mouse(proto.InputDispatchMouseEventTypeMouseMoved, fx+8*i, fy+2*i); err != nil {
			return err
		}
	}
	wait()
	if started.Data == nil {
		_ = mouse(proto.InputDispatchMouseEventTypeMouseReleased, fx, fy)
		return fmt.Errorf("no drag started")
	}
	time.Sleep(100 * time.Millisecond) // Sortable marks the row in a timer
	for _, t := range []proto.InputDispatchDragEventType{
		proto.InputDispatchDragEventTypeDragEnter,
		proto.InputDispatchDragEventTypeDragOver,
		proto.InputDispatchDragEventTypeDrop,
	} {
		if err := (proto.InputDispatchDragEvent{Type: t, X: tx, Y: ty, Data: started.Data}).Call(page); err != nil {
			return err
		}
	}
	return mouse(proto.InputDispatchMouseEventTypeMouseReleased, tx, ty)
}
