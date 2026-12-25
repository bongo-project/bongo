package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/bongo-project/bongo/internal/web/middleware"
)

// Every control command takes the secret from a file or the environment, and
// warns when it is an argument.
func TestSecretFlagsAreDeprecated(t *testing.T) {
	n := 0
	var walk func(*cobra.Command)
	walk = func(c *cobra.Command) {
		for _, fs := range []*pflag.FlagSet{c.Flags(), c.PersistentFlags()} {
			for _, name := range []string{"session-secret", "password"} {
				f := fs.Lookup(name)
				if f == nil {
					continue
				}
				n++
				if f.Deprecated == "" || fs.Lookup(name+"-file") == nil {
					t.Errorf("%s: --%s has no warning or no --%s-file", c.CommandPath(), name, name)
				}
			}
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(rootCmd)
	if n < 10 {
		t.Errorf("found %d secret flags; is the walk broken?", n)
	}
}

func TestUserCreateReadsSecretsFromFiles(t *testing.T) {
	const secret = "control-test-secret-0123456789"
	var body string
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"user_id":"u1"}`))
	})
	srv := httptest.NewServer(middleware.RequireInternalAuth([]byte(secret))(h))
	defer srv.Close()

	dir := t.TempDir()
	write := func(name, v string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	t.Setenv(envSessionSecret, "")
	run := func(pwFile, secretFile string) error {
		userEmail, userPassword, userPasswordFile = "a@example.org", "", pwFile
		userHTTPAddr, userSessionSecret, sessionSecretFile = srv.URL, "", secretFile
		defer func() { userEmail, userPasswordFile, sessionSecretFile = "", "", "" }()
		return runUserCreate(userCreateCmd, nil)
	}
	if err := run(write("pw", "s3cret pass"), write("secret", secret)); err != nil || !strings.Contains(body, `"password":"s3cret pass"`) {
		t.Errorf("create: %v, sent %s", err, body)
	}
	if err := run(write("pw", "x"), write("bad", "another")); err == nil || !strings.Contains(err.Error(), "--session-secret-file") {
		t.Errorf("wrong secret: %v", err)
	}
}
