package main

import (
	"fmt"
	"time"

	"github.com/go-rod/rod"
)

// phaseComposeFormat switches the compose form between rich and plain text. The
// form builds the editor again on every switch, so the text has to be carried
// over.
func phaseComposeFormat(c *checker, page *rod.Page) {
	fmt.Println("\n--- Compose: switching the format ---")
	if err := nav(page, "/compose"); err != nil {
		c.check("Compose", "Navigate to compose", err)
		return
	}
	const sig = "-- \nAlice <a@example.com>"
	run := func(js string) string {
		out := evalPage(page, js)
		time.Sleep(150 * time.Millisecond)
		return out
	}
	// The seeded user has no signature; set the block the server would send.
	run(`(function(){ document.querySelector('[data-signature]').dataset.signature = '\n\n-- \nAlice <a@example.com>'; return ''; })()`)
	typeRich := func(html string) {
		run(fmt.Sprintf(`(function(){ var e = document.querySelector('.compose-form [data-editor]'); e.innerHTML = %q; e.dispatchEvent(new Event('input', {bubbles: true})); return ''; })()`, html))
	}
	typePlain := func(text string) {
		run(fmt.Sprintf(`(function(){ document.querySelector('.compose-form textarea[name="body"]').value = %q; return ''; })()`, text))
	}
	toPlain := func() {
		run(`(function(){ document.querySelectorAll('.compose-mode-toggle button')[1].click(); return ''; })()`)
	}
	toRich := func() {
		run(`(function(){ document.querySelectorAll('.compose-mode-toggle button')[0].click(); return ''; })()`)
	}
	plain := func() string {
		return run(`(function(){ var b = document.querySelector('.compose-form textarea[name="body"]'); return b ? b.value : 'no plain editor'; })()`)
	}
	rich := func() string {
		return run(`(function(){ var e = document.querySelector('.compose-form [data-editor]'); return e ? e.innerHTML : 'no rich editor'; })()`)
	}
	submitted := func() string {
		return run(`(function(){ var f = new FormData(document.querySelector('.compose-form')); return f.get('body_mode') + '|' + f.getAll('body').length + '|' + f.get('body'); })()`)
	}
	same := func(name, got, want string) {
		var err error
		if got != want {
			err = fmt.Errorf("got %q, want %q", got, want)
		}
		c.check("Compose", name, err)
	}

	// The toolbar's buttons find the editor they belong to.
	run(`(function(){ window.__picker = 0; var i = document.querySelector('.compose-form [data-img-input]'); i.addEventListener('click', function(e){ window.__picker++; e.preventDefault(); }); document.querySelector('.compose-form [x-on\\:click="triggerImagePicker()"]').click(); return ''; })()`)
	same("The image button opens the file picker", run(`String(window.__picker)`), "1")

	const html = `<b>Hello &lt;Bob&gt;</b><br><br>Second <a href="https://example.com/">link</a><div>Third</div><div><br></div><ul><li>one</li><li>two</li></ul>`
	typeRich(html)
	toPlain()
	same("Rich to plain keeps the text and adds the signature", plain(),
		"Hello <Bob>\n\nSecond link (https://example.com/)\nThird\n\n- one\n- two\n\n"+sig)
	toRich()
	same("Back to rich restores the formatting", rich(), html)
	same("The form submits the restored text once", submitted(), "rich|1|"+html)
	toPlain()
	typePlain("Line 1\n\n  indented <script>alert(1)</script>\n\n" + sig)
	toRich()
	same("Edited plain text is escaped and loses the signature", rich(),
		`<div>Line 1</div><div><br></div><div>&nbsp; indented &lt;script&gt;alert(1)&lt;/script&gt;</div>`)
	toPlain()
	same("Back to plain restores the edited text", plain(), "Line 1\n\n  indented <script>alert(1)</script>\n\n"+sig)
	typePlain("")
	toRich()
	same("An emptied text stays empty", rich(), "")
	run(`(function(){ document.querySelector('[x-on\\:click="toggleSource()"]').click(); return ''; })()`)
	run(`(function(){ document.querySelector('.compose-form [data-source]').value = '<i>From the HTML view</i>'; return ''; })()`)
	same("The HTML button shows the HTML view", run(`document.querySelector('.compose-form [data-source]').style.display === 'none' ? 'hidden' : 'shown'`), "shown")
	toPlain()
	same("Text typed in the HTML view is kept", plain(), "From the HTML view\n\n"+sig)
}
