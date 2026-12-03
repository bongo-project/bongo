# Third-party notices

Bongo is licensed under the GNU Affero General Public License v3.0 (see
LICENSE). It includes the third-party software below, each under its own
licence. This file reproduces the notices those licences require.

Go module dependencies are listed in `go.mod`; each module's own licence is in
its source. Only the modules that ship an Apache-2.0 NOTICE file are reproduced
in part 2, because Apache-2.0 section 4(d) asks for those to travel with
copies.

ACME certificate issuance uses `golang.org/x/crypto/acme` (BSD-3-Clause), part
of `golang.org/x/crypto`, which `go.mod` already required; no new module was
added for it.

`github.com/emersion/go-imap/v2` is replaced in `go.mod` by the fork
`github.com/bongo-project/go-imap` (MIT, like upstream), branch `bongo`. It is
upstream's `v2` branch plus two changes: server ACL support (RFC 4314) from
upstream pull request #730 by Dejan Strbac, and server QUOTA support
(RFC 9208) adapted from commit c90f7a7 of `github.com/0kaba0hub/go-imap` by
0kaba0hub.

The update service (`cmd/bongo-update`) uses `github.com/jackc/pgx/v5` (MIT,
Copyright (c) 2013-2021 Jack Christensen) with its dependencies
`github.com/jackc/puddle/v2` (MIT), `github.com/jackc/pgpassfile` (MIT) and
`github.com/jackc/pgservicefile` (MIT). None of them ships an Apache-2.0 NOTICE
file, so nothing is reproduced in part 2; each module's licence is in its source.

LDAP authentication (`internal/ldapauth`) uses `github.com/go-ldap/ldap/v3`
v3.4.13 (MIT, Copyright (c) 2011-2015 Michael Mitton, portions copyright
(c) 2015-2024 go-ldap Authors) with its dependencies
`github.com/go-asn1-ber/asn1-ber` v1.5.8-0.20250403174932-29230038a667 (MIT,
Copyright (c) 2011-2015 Michael Mitton, portions copyright (c) 2015-2016
go-asn1-ber Authors) and `github.com/Azure/go-ntlmssp` v0.1.0 (MIT, Copyright
(c) 2016 Microsoft). None of them ships an Apache-2.0 NOTICE file, so nothing
is reproduced in part 2; each module's licence is in its source.

The blob store (`internal/store`, in the server binary) compresses message bodies with
`github.com/klauspost/compress` v1.20.2 (BSD-3-Clause, Copyright (c) 2012 The Go Authors and
(c) 2019 Klaus Post; parts of the module are under MIT and Apache-2.0 as its README states, none in
the `zstd` package and its internal packages that are used). Only the `zstd` package is imported. It
was first used by the storage measurement in `scripts/loadgen` (`loadgen storage`, a test tool in the
load-test bundle), which is why it was already a direct dependency, raised from the indirect v1.19.1
to v1.20.2, which fixes GO-2026-6865 (a panic decoding two-block zstd frames). The pin stays
exact. It ships no Apache-2.0 NOTICE file, so nothing is reproduced in part 2; its licence is in its
source.

The search index (`internal/store`) sets the page size of `go.etcd.io/bbolt` v1.4.0 (MIT,
Copyright (c) 2013 Ben Johnson), the file store under Bleve's scorch index, through its
exported `DefaultOptions`. It was already in `go.mod` as an indirect dependency at the same
version; the store makes it direct. It ships no Apache-2.0 NOTICE file, so nothing is
reproduced in part 2; its licence is in its source.

S/MIME signature checks in the web view (`internal/smime`) use
`github.com/smallstep/pkcs7` v0.2.3 (MIT, Copyright (c) 2015 Andrew Smith), the
maintained fork of `go.mozilla.org/pkcs7`. It ships no Apache-2.0 NOTICE file, so
nothing is reproduced in part 2; its licence is in its source.

## 1. Vendored static assets (`internal/web/static/`)

| Asset | File | Version | Licence | Copyright |
|---|---|---|---|---|
| htmx | `js/htmx.min.js` | 2.0.4 | 0BSD | no copyright line in upstream licence (see below) |
| Alpine.js | `js/alpine.min.js` | 3.14.8 | MIT | © 2019-2021 Caleb Porzio and contributors |
| Alpine.js (CSP build) | `js/alpine-csp.min.js` | 3.15.11 | MIT | © 2019-2025 Caleb Porzio and contributors |
| Sortable | `js/sortable.min.js` | 1.15.6 | MIT | (c) 2019 All contributors to Sortable |
| Geist | `fonts/Geist-*.woff2` | 1.8.2 | SIL OFL-1.1 | 2024 The Geist Project Authors |
| Geist Mono | `fonts/GeistMono-*.woff2` | 1.8.2 | SIL OFL-1.1 | 2024 The Geist Project Authors |
| Lucide icons | inline SVG paths in `internal/web/templates/icons.go` | main (2026-10) | ISC, with MIT for Feather-derived icons | 2026 Lucide Icons and Contributors; 2013-present Cole Bemis |

Licence texts and copyright lines were taken from the upstream repositories
(fetched from raw.githubusercontent.com): bigskysoftware/htmx v2.0.4 `LICENSE`,
alpinejs/alpine v3.14.8 and v3.15.11 `LICENSE.md`, SortableJS/Sortable 1.15.6
`LICENSE`, the vercel/geist-font v1.8.2 release zip `OFL.txt`, and
lucide-icons/lucide `LICENSE` on the main branch. The Geist copyright line is
also embedded in the font files themselves.

The font files are the eighteen static woff2 files from the vercel/geist-font
v1.8.2 release, one per weight 100 to 900:
`Geist-{Thin,ExtraLight,Light,Regular,Medium,SemiBold,Bold,ExtraBold,Black}.woff2`
and `GeistMono-{Thin,ExtraLight,Light,Regular,Medium,SemiBold,Bold,ExtraBold,Black}.woff2`,
with the licence in `fonts/OFL.txt`.

### 0BSD (htmx)

The upstream htmx licence names no copyright holder.

Zero-Clause BSD
=============

Permission to use, copy, modify, and/or distribute this software for
any purpose with or without fee is hereby granted.

THE SOFTWARE IS PROVIDED “AS IS” AND THE AUTHOR DISCLAIMS ALL
WARRANTIES WITH REGARD TO THIS SOFTWARE INCLUDING ALL IMPLIED WARRANTIES
OF MERCHANTABILITY AND FITNESS. IN NO EVENT SHALL THE AUTHOR BE LIABLE
FOR ANY SPECIAL, DIRECT, INDIRECT, OR CONSEQUENTIAL DAMAGES OR ANY
DAMAGES WHATSOEVER RESULTING FROM LOSS OF USE, DATA OR PROFITS, WHETHER IN
AN ACTION OF CONTRACT, NEGLIGENCE OR OTHER TORTIOUS ACTION, ARISING OUT
OF OR IN CONNECTION WITH THE USE OR PERFORMANCE OF THIS SOFTWARE.

### MIT (Alpine.js, Sortable)

Copyright holders are in the table above and apply to the asset named there.

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.

### SIL Open Font License 1.1 (Geist, Geist Mono)

Copyright 2024 The Geist Project Authors (https://github.com/vercel/geist-font.git)

This Font Software is licensed under the SIL Open Font License, Version 1.1.
This license is copied below, and is also available with a FAQ at:
https://openfontlicense.org


-----------------------------------------------------------
SIL OPEN FONT LICENSE Version 1.1 - 26 February 2007
-----------------------------------------------------------

PREAMBLE
The goals of the Open Font License (OFL) are to stimulate worldwide
development of collaborative font projects, to support the font creation
efforts of academic and linguistic communities, and to provide a free and
open framework in which fonts may be shared and improved in partnership
with others.

The OFL allows the licensed fonts to be used, studied, modified and
redistributed freely as long as they are not sold by themselves. The
fonts, including any derivative works, can be bundled, embedded, 
redistributed and/or sold with any software provided that any reserved
names are not used by derivative works. The fonts and derivatives,
however, cannot be released under any other type of license. The
requirement for fonts to remain under this license does not apply
to any document created using the fonts or their derivatives.

DEFINITIONS
"Font Software" refers to the set of files released by the Copyright
Holder(s) under this license and clearly marked as such. This may
include source files, build scripts and documentation.

"Reserved Font Name" refers to any names specified as such after the
copyright statement(s).

"Original Version" refers to the collection of Font Software components as
distributed by the Copyright Holder(s).

"Modified Version" refers to any derivative made by adding to, deleting,
or substituting -- in part or in whole -- any of the components of the
Original Version, by changing formats or by porting the Font Software to a
new environment.

"Author" refers to any designer, engineer, programmer, technical
writer or other person who contributed to the Font Software.

PERMISSION & CONDITIONS
Permission is hereby granted, free of charge, to any person obtaining
a copy of the Font Software, to use, study, copy, merge, embed, modify,
redistribute, and sell modified and unmodified copies of the Font
Software, subject to the following conditions:

1) Neither the Font Software nor any of its individual components,
in Original or Modified Versions, may be sold by itself.

2) Original or Modified Versions of the Font Software may be bundled,
redistributed and/or sold with any software, provided that each copy
contains the above copyright notice and this license. These can be
included either as stand-alone text files, human-readable headers or
in the appropriate machine-readable metadata fields within text or
binary files as long as those fields can be easily viewed by the user.

3) No Modified Version of the Font Software may use the Reserved Font
Name(s) unless explicit written permission is granted by the corresponding
Copyright Holder. This restriction only applies to the primary font name as
presented to the users.

4) The name(s) of the Copyright Holder(s) or the Author(s) of the Font
Software shall not be used to promote, endorse or advertise any
Modified Version, except to acknowledge the contribution(s) of the
Copyright Holder(s) and the Author(s) or with their explicit written
permission.

5) The Font Software, modified or unmodified, in part or in whole,
must be distributed entirely under this license, and must not be
distributed under any other license. The requirement for fonts to
remain under this license does not apply to any document created
using the Font Software.

TERMINATION
This license becomes null and void if any of the above conditions are
not met.

DISCLAIMER
THE FONT SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND,
EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO ANY WARRANTIES OF
MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT
OF COPYRIGHT, PATENT, TRADEMARK, OR OTHER RIGHT. IN NO EVENT SHALL THE
COPYRIGHT HOLDER BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY,
INCLUDING ANY GENERAL, SPECIAL, INDIRECT, INCIDENTAL, OR CONSEQUENTIAL
DAMAGES, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING
FROM, OUT OF THE USE OR INABILITY TO USE THE FONT SOFTWARE OR FROM
OTHER DEALINGS IN THE FONT SOFTWARE.

### ISC and MIT (Lucide icons)

The icon paths are taken from Lucide, whose licence file is reproduced in full
below. It covers Lucide under ISC and the Feather-derived icons under MIT.

```
ISC License

Copyright (c) 2026 Lucide Icons and Contributors

Permission to use, copy, modify, and/or distribute this software for any
purpose with or without fee is hereby granted, provided that the above
copyright notice and this permission notice appear in all copies.

THE SOFTWARE IS PROVIDED "AS IS" AND THE AUTHOR DISCLAIMS ALL WARRANTIES
WITH REGARD TO THIS SOFTWARE INCLUDING ALL IMPLIED WARRANTIES OF
MERCHANTABILITY AND FITNESS. IN NO EVENT SHALL THE AUTHOR BE LIABLE FOR
ANY SPECIAL, DIRECT, INDIRECT, OR CONSEQUENTIAL DAMAGES OR ANY DAMAGES
WHATSOEVER RESULTING FROM LOSS OF USE, DATA OR PROFITS, WHETHER IN AN
ACTION OF CONTRACT, NEGLIGENCE OR OTHER TORTIOUS ACTION, ARISING OUT OF
OR IN CONNECTION WITH THE USE OR PERFORMANCE OF THIS SOFTWARE.

---

The following Lucide icons are derived from the Feather project:

airplay, alert-circle, alert-octagon, alert-triangle, aperture, arrow-down-circle, arrow-down-left, arrow-down-right, arrow-down, arrow-left-circle, arrow-left, arrow-right-circle, arrow-right, arrow-up-circle, arrow-up-left, arrow-up-right, arrow-up, at-sign, calendar, cast, check, chevron-down, chevron-left, chevron-right, chevron-up, chevrons-down, chevrons-left, chevrons-right, chevrons-up, circle, clipboard, clock, code, columns, command, compass, corner-down-left, corner-down-right, corner-left-down, corner-left-up, corner-right-down, corner-right-up, corner-up-left, corner-up-right, crosshair, database, divide-circle, divide-square, dollar-sign, download, external-link, feather, frown, hash, headphones, help-circle, info, italic, key, layout, life-buoy, link-2, link, loader, lock, log-in, log-out, maximize, meh, minimize, minimize-2, minus-circle, minus-square, minus, monitor, moon, more-horizontal, more-vertical, move, music, navigation-2, navigation, octagon, pause-circle, percent, plus-circle, plus-square, plus, power, radio, rss, search, server, share, shopping-bag, sidebar, smartphone, smile, square, table-2, tablet, target, terminal, trash-2, trash, triangle, tv, type, upload, x-circle, x-octagon, x-square, x, zoom-in, zoom-out

The MIT License (MIT) (for the icons listed above)

Copyright (c) 2013-present Cole Bemis

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```

## 2. Go modules shipping an Apache-2.0 NOTICE file

The text of Apache License 2.0 is in each module's `LICENSE` and at
https://www.apache.org/licenses/LICENSE-2.0. The NOTICE files below are
reproduced from the module versions in `go.mod`.

### github.com/agext/levenshtein v1.2.1

```
Alrux Go EXTensions (AGExt) - package levenshtein
Copyright 2016 ALRUX Inc.

This product includes software developed at ALRUX Inc.
(http://www.alrux.com/).
```

### github.com/pquerna/otp v1.5.0

```
otp
Copyright (c) 2014, Paul Querna

This product includes software developed by 
Paul Querna (http://paul.querna.org/).
```

### github.com/prometheus/client_golang v1.23.2

```
Prometheus instrumentation library for Go applications
Copyright 2012-2015 The Prometheus Authors

This product includes software developed at
SoundCloud Ltd. (http://soundcloud.com/).


The following components are included in this product:

perks - a fork of https://github.com/bmizerany/perks
https://github.com/beorn7/perks
Copyright 2013-2015 Blake Mizerany, Björn Rabenstein
See https://github.com/beorn7/perks/blob/master/README.md for license details.

Go support for Protocol Buffers - Google's data interchange format
http://github.com/golang/protobuf/
Copyright 2010 The Go Authors
See source code for license details.
```

### github.com/prometheus/client_model v0.6.2

```
Data model artifacts for Prometheus.
Copyright 2012-2015 The Prometheus Authors

This product includes software developed at
SoundCloud Ltd. (http://soundcloud.com/).
```

### github.com/prometheus/common v0.66.1

```
Common libraries shared by Prometheus Go components.
Copyright 2015 The Prometheus Authors

This product includes software developed at
SoundCloud Ltd. (http://soundcloud.com/).
```

### github.com/prometheus/procfs v0.16.1

```
procfs provides functions to retrieve system, kernel and process
metrics from the pseudo-filesystem proc.

Copyright 2014-2015 The Prometheus Authors

This product includes software developed at
SoundCloud Ltd. (http://soundcloud.com/).
```

### go.yaml.in/yaml/v2 v2.4.2

```
Copyright 2011-2016 Canonical Ltd.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
```

### go.yaml.in/yaml/v3 v3.0.4

```
Copyright 2011-2016 Canonical Ltd.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
```
