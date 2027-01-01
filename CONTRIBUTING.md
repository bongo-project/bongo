# Contributing to Bongo

Bug reports, fixes, translations and documentation are all welcome. Everyone who
takes part follows the [code of conduct](CODE_OF_CONDUCT.md).

**Security problems do not go in a public issue.** Report them as
[SECURITY.md](SECURITY.md) describes.

## Reporting a bug

Open an issue with the bug form. The version, the steps and the log lines around
the problem help most. Remove addresses, host names, message text and passwords
from logs and headers before you paste them: issues are public.

## Suggesting a change

Open an issue before you write a larger change, so that the work is not wasted if
it does not fit. Bongo 1.x is a single-node server. Clustering is planned for
2.0. Small fixes need no issue.

## Translations

The texts are in `internal/i18n/messages/`, one JSON file per language, and
`en.json` is the source. You can edit a file on GitHub without building anything.
Keep the keys and placeholders such as `%s` and `%d` as they are. For a correction you do not want to
make yourself, open an issue with the translation form.

## Building and testing

You need the Go version in `go.mod`, `make`, and the `templ` command at the version
in `go.mod`:

```bash
go install github.com/a-h/templ/cmd/templ@$(go list -m -f '{{.Version}}' github.com/a-h/templ)
make dev          # build, start a server with test data on http://localhost:8080
make test         # unit tests
make lint         # golangci-lint
make test-all     # everything that runs real servers too; run it before a larger pull request
```

[docs/dev-quickstart.md](docs/dev-quickstart.md) lists the ports and the test
users.

## Before you change code

- Read the design note of the feature in `docs/design/`. The notes hold the rules
  that a review checks.
- `CLAUDE.md` holds the architecture and the conventions. They apply to people and
  to coding assistants.
- Every write goes through Raft with `ApplyCommand()`. A handler never writes to
  Pebble directly.
- After editing a `.templ` file, run `make generate` and commit the generated file.
- A text that users see needs a key in every language file.
- Scripts, styles and fonts are served from the binary. Do not link to a CDN.

## Pull requests

- Branch from `main`, and keep one subject per pull request.
- Add a test that fails without your change.
- Write commit messages as
  [conventional commits](https://www.conventionalcommits.org/), for example
  `fix(imap): keep flags on copy`.
- Coding assistants are fine. You are responsible for what you submit: read it, run
  it and be able to explain it.
- All checks must pass before a merge.

Bongo has a single maintainer, so a review can take a while.

## Licence

Bongo is licensed under the [GNU AGPL v3.0](LICENSE). By contributing you agree
that your contribution is under the same licence.
