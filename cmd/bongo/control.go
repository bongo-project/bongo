package main

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/spf13/pflag"

	"github.com/bongo-project/bongo/internal/secretinput"
	"github.com/bongo-project/bongo/internal/security"
)

const envSessionSecret = "BONGO_WEB_SESSION_SECRET"

// errControlUnauthorized is what every control command says when the server
// does not accept its signature.
var errControlUnauthorized = errors.New("server returned 401 Unauthorized: the secret must be the node's web.session_secret; set " + envSessionSecret + " or pass --session-secret-file")

// sessionSecretFile is the --session-secret-file of the command being run.
var sessionSecretFile string

// addSessionSecretFlags adds the flags that name the secret control requests
// are signed with. value receives the deprecated --session-secret.
func addSessionSecretFlags(fs *pflag.FlagSet, value *string) {
	fs.StringVar(&sessionSecretFile, "session-secret-file", "", "file with the node's web.session_secret, or - for standard input (default: the environment variable "+envSessionSecret+")")
	fs.StringVar(value, "session-secret", "", "web.session_secret of the node")
	deprecateSecretFlag(fs, "session-secret", "set "+envSessionSecret+" or use --session-secret-file")
}

// deprecateSecretFlag keeps a flag that carries a secret working for existing
// scripts, but hides it and warns when it is used.
func deprecateSecretFlag(fs *pflag.FlagSet, name, instead string) {
	if err := fs.MarkDeprecated(name, "every account on this computer can read it while the command runs; "+instead); err != nil {
		panic(err)
	}
}

// readSessionSecret returns the secret to sign control requests with, or "".
func readSessionSecret(value string) (string, error) {
	return secretinput.Source{Name: "session-secret", Value: value, File: sessionSecretFile, Env: envSessionSecret}.Read()
}

// signControl signs req when a session secret is known.
func signControl(req *http.Request, value string) error {
	secret, err := readSessionSecret(value)
	if err != nil {
		return err
	}
	if secret != "" {
		security.SignInternalRequest(req, []byte(secret))
	}
	return nil
}

// controlRequest performs a signed call without a body to an /internal/
// endpoint of the node at addr.
func controlRequest(method, url, addr, secretFlag string) (*http.Response, error) {
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		return nil, fmt.Errorf("building request: %w", err)
	}
	if err := signControl(req, secretFlag); err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("connecting to %s: %w", addr, err)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		if err := resp.Body.Close(); err != nil {
			return nil, fmt.Errorf("closing response body: %w", err)
		}
		return nil, errControlUnauthorized
	}
	return resp, nil
}
