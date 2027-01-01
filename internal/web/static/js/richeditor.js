// richeditor.js — Pure rich-editor helper functions for the Alpine.js richEditor component.
// Loaded as a plain <script> before bongo.js. Exposes window.RichEditor.
// No build step, no CDN, no inline scripts.
(function (global) {
  'use strict';

  var IMAGE_CAP_BYTES = 1 * 1024 * 1024; // 1 MB

  // escapeHTML turns & < > " into safe HTML entities for use inside double-quoted
  // attribute values. Single quotes are intentionally not escaped — insertImageHTML
  // uses double-quoted attributes so this is safe. Any caller that switches to
  // single-quoted attributes MUST also escape apostrophes (replace /'/g with '&#39;').
  function escapeHTML(str) {
    if (typeof str !== 'string') return '';
    return str
      .replace(/&/g, '&amp;')
      .replace(/</g, '&lt;')
      .replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;');
  }

  // buildDataURI assembles a data: URI from a base64 string and MIME type.
  // This is a pure helper exposed on window.RichEditor for testing and direct use.
  // The shipping insertImage path uses fileToDataURI (which gets the full data: URI
  // from FileReader) and does not call buildDataURI internally.
  function buildDataURI(base64, mimeType) {
    return 'data:' + mimeType + ';base64,' + base64;
  }

  // checkImageSize returns true when the file size is within the byte cap.
  function checkImageSize(file, capBytes) {
    return !!(file && file.size <= capBytes);
  }

  // insertImageHTML returns an <img> tag with the dataURI as src and optional altText.
  // Both values are HTML-escaped to prevent injection.
  function insertImageHTML(dataURI, altText) {
    var safeAlt = escapeHTML(altText || '');
    var safeSrc = escapeHTML(dataURI || '');
    return '<img src="' + safeSrc + '" alt="' + safeAlt + '">';
  }

  // fileToDataURI reads a File via FileReader and resolves to a data: URI string.
  // Rejects with an Error if the file exceeds capBytes.
  function fileToDataURI(file, capBytes) {
    return new Promise(function (resolve, reject) {
      if (!checkImageSize(file, capBytes)) {
        reject(new Error('Image exceeds ' + capBytes + ' byte limit'));
        return;
      }
      var reader = new FileReader();
      reader.onload = function (e) {
        resolve(e.target.result);
      };
      reader.onerror = function () {
        reject(new Error('Failed to read image file'));
      };
      reader.readAsDataURL(file);
    });
  }

  // syncToSource returns the current innerHTML from a contenteditable element.
  function syncToSource(editorEl) {
    return editorEl ? editorEl.innerHTML : '';
  }

  // syncFromSource returns the HTML string as-is for setting innerHTML from a textarea.
  function syncFromSource(html) {
    return typeof html === 'string' ? html : '';
  }

  // resolveFieldName returns the hidden-input field name from an element dataset.
  // Falls back to 'body' when the fieldName attribute is absent or an empty string,
  // so the default compose wiring (no data-field-name attribute) is unaffected.
  // This pure helper is exposed for independent unit testing.
  function resolveFieldName(dataset) {
    return (dataset && dataset.fieldName) || 'body';
  }

  // inertBody parses html in a document of its own: no script runs and no image loads.
  function inertBody(html) {
    return new DOMParser().parseFromString('<!DOCTYPE html><body>' + (html || ''), 'text/html').body;
  }

  // canonicalHTML returns html as a browser writes it back from innerHTML, so
  // that it can be compared with the content of an editor it was put into.
  function canonicalHTML(html) {
    return inertBody(html).innerHTML;
  }

  var BLOCK_TAGS = /^(ADDRESS|ARTICLE|BLOCKQUOTE|DD|DIV|DL|DT|FIGURE|FOOTER|H[1-6]|HEADER|HR|LI|OL|P|PRE|SECTION|TABLE|TR|UL)$/;

  // htmlToText turns the editor's HTML into plain text for the plain editor.
  function htmlToText(html) {
    var out = '';
    function newline() {
      if (out !== '' && !out.endsWith('\n')) out += '\n';
    }
    function walk(node, pre) {
      node.childNodes.forEach(function (child) {
        if (child.nodeType === 3) {
          var text = child.nodeValue;
          if (!pre) {
            text = text.replace(/[ \t\r\n]+/g, ' ');
            if (out === '' || out.endsWith('\n')) text = text.replace(/^ /, '');
          }
          out += text.replace(/\u00a0/g, ' ');
          return;
        }
        if (child.nodeType !== 1) return;
        var tag = child.tagName;
        if (tag === 'SCRIPT' || tag === 'STYLE') return;
        if (tag === 'BR') {
          // A <br> that ends a block only keeps an empty line open.
          if (child.nextSibling || child === node.firstChild || !BLOCK_TAGS.test(node.tagName)) out += '\n';
          return;
        }
        var block = BLOCK_TAGS.test(tag);
        if (block) newline();
        if (tag === 'LI') out += '- ';
        var start = out.length;
        walk(child, pre || tag === 'PRE');
        if (tag === 'A') {
          var href = child.getAttribute('href') || '';
          var label = out.slice(start).trim();
          if (/^https?:/i.test(href) && label !== href) out += ' (' + href + ')';
        }
        if (block) newline();
        if (tag === 'P' && child.nextElementSibling) out += '\n';
      });
    }
    walk(inertBody(html), false);
    return out.replace(/\n$/, '');
  }

  // textToHTML turns plain text into HTML for the rich editor, a <div> per line
  // as the editor itself writes them. Everything in the text is escaped.
  function textToHTML(text) {
    text = (text || '').replace(/\r\n?/g, '\n');
    if (text === '') return '';
    return text.split('\n').map(function (line) {
      var html = escapeHTML(line).replace(/\t/g, '    ').replace(/^ | (?= )/g, '&nbsp;');
      return '<div>' + (html || '<br>') + '</div>';
    }).join('');
  }

  // withSignature adds the signature block to text, unless it is there.
  function withSignature(text, signature) {
    var block = (signature || '').trim();
    if (block === '' || text.indexOf(block) >= 0) return text;
    return text.replace(/\s+$/, '') + '\n\n' + block;
  }

  // withoutSignature removes the signature block from text.
  function withoutSignature(text, signature) {
    var block = (signature || '').trim();
    var at = block === '' ? -1 : text.indexOf(block);
    if (at < 0) return text;
    var before = text.slice(0, at).replace(/\s+$/, '');
    var after = text.slice(at + block.length).replace(/^\n+/, '');
    return before && after ? before + '\n\n' + after : before || after;
  }

  global.RichEditor = {
    canonicalHTML: canonicalHTML,
    htmlToText: htmlToText,
    textToHTML: textToHTML,
    withSignature: withSignature,
    withoutSignature: withoutSignature,
    IMAGE_CAP_BYTES: IMAGE_CAP_BYTES,
    escapeHTML: escapeHTML,
    buildDataURI: buildDataURI,
    checkImageSize: checkImageSize,
    insertImageHTML: insertImageHTML,
    fileToDataURI: fileToDataURI,
    syncToSource: syncToSource,
    syncFromSource: syncFromSource,
    resolveFieldName: resolveFieldName
  };
}(typeof globalThis !== 'undefined' ? globalThis : typeof window !== 'undefined' ? window : {}));
