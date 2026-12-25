package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/viper"
)

// realpath resolves symlinks so macOS /var → /private/var comparisons don't fail.
func realpath(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		return p
	}
	return r
}

// writeHCL writes a minimal valid HCL file to the given path.
func writeHCL(t *testing.T, path string) {
	t.Helper()
	content := `server { role = "dev" }` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("writeHCL: %v", err)
	}
}

func TestDiscoverFlagPath(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "custom.hcl")
	writeHCL(t, cfgPath)

	// Ensure env var and cwd candidates don't interfere.
	t.Setenv(envVarConfig, "")

	got, err := DiscoverConfigFile(cfgPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != cfgPath {
		t.Errorf("got %q, want %q", got, cfgPath)
	}
}

func TestDiscoverFlagNotFound(t *testing.T) {
	_, err := DiscoverConfigFile("/nonexistent/path/bongo.hcl")
	if err == nil {
		t.Fatal("expected error for missing explicit flag path, got nil")
	}
}

func TestDiscoverEnvVar(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "env.hcl")
	writeHCL(t, cfgPath)

	t.Setenv(envVarConfig, cfgPath)

	got, err := DiscoverConfigFile("")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	abs, _ := filepath.Abs(cfgPath)
	if realpath(t, got) != realpath(t, abs) {
		t.Errorf("got %q, want %q", got, abs)
	}
}

// Going on without the file that was asked for would start with another
// configuration, in the end dev mode with an empty store.
func TestDiscoverEnvVarMissingFileIsAnError(t *testing.T) {
	t.Setenv(envVarConfig, filepath.Join(t.TempDir(), "bongo.hcl"))
	if got, err := DiscoverConfigFile(""); err == nil || !strings.Contains(err.Error(), envVarConfig) {
		t.Fatalf("got %q, %v; want an error naming %s", got, err, envVarConfig)
	}
}

// The dev administrator has a published password, so the dev role listens on
// this computer only unless the file or a flag says otherwise.
func TestDevBindsLoopbackByDefault(t *testing.T) {
	t.Setenv(envVarConfig, "")
	t.Setenv("BONGO_BIND", "")
	t.Setenv("BONGO_ROLE", "")
	example, err := os.ReadFile("../../deploy/bongo.example.hcl")
	if err != nil {
		t.Fatal(err)
	}
	const bindLine = `  bind_addr = "0.0.0.0"` + "\n"
	server := string(example)
	dev := strings.Replace(server, `role = "server"`, `role = "dev"`, 1)
	if dev == server || !strings.Contains(dev, bindLine) {
		t.Fatal("the example configuration changed; adapt this test")
	}
	t.Chdir(t.TempDir())
	for _, tt := range []struct{ name, file, bind, want string }{
		{"no file", "", "", "127.0.0.1"},
		{"file without an address", strings.Replace(dev, bindLine, "", 1), "", "127.0.0.1"},
		{"file with an address", dev, "", "0.0.0.0"},
		{"flag", "", "0.0.0.0", "0.0.0.0"},
		{"server role", strings.Replace(server, bindLine, "", 1), "", "0.0.0.0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v := viper.New()
			if tt.file != "" {
				p := filepath.Join(t.TempDir(), "bongo.hcl")
				if err := os.WriteFile(p, []byte(tt.file+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				v.Set("config", p)
			}
			if tt.bind != "" {
				v.Set("bind", tt.bind)
			}
			cfg, _, _, err := LoadWithDiscovery(v)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Server.BindAddr != tt.want {
				t.Errorf("bind address = %q, want %q", cfg.Server.BindAddr, tt.want)
			}
		})
	}
}

func TestDiscoverCWD(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "bongo.hcl")
	writeHCL(t, cfgPath)

	// Clear env var so it doesn't shadow CWD.
	t.Setenv(envVarConfig, "")

	orig, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { os.Chdir(orig) }) //nolint:errcheck

	got, err := DiscoverConfigFile("")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	abs, _ := filepath.Abs(cfgPath)
	if realpath(t, got) != realpath(t, abs) {
		t.Errorf("got %q, want %q", got, abs)
	}
}

func TestDiscoverDefaults(t *testing.T) {
	// No flag, no env var, CWD has no bongo.hcl, /etc/bongo/bongo.hcl not present.
	dir := t.TempDir()
	t.Setenv(envVarConfig, "")

	orig, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { os.Chdir(orig) }) //nolint:errcheck

	got, err := DiscoverConfigFile("")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// We expect either "" (if /etc/bongo/bongo.hcl doesn't exist) or that path.
	// In CI /etc/bongo/bongo.hcl almost certainly doesn't exist, so assert "".
	if _, statErr := os.Stat("/etc/bongo/bongo.hcl"); os.IsNotExist(statErr) {
		if got != "" {
			t.Errorf("expected empty path when no config exists, got %q", got)
		}
	}
}

func TestDiscoverSystemDefault(t *testing.T) {
	// Only run if /etc/bongo/bongo.hcl actually exists on the test host.
	if _, err := os.Stat("/etc/bongo/bongo.hcl"); os.IsNotExist(err) {
		t.Skip("/etc/bongo/bongo.hcl not present on this host")
	}

	// Make sure flag and env are clear, and CWD has no bongo.hcl.
	dir := t.TempDir()
	t.Setenv(envVarConfig, "")

	orig, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { os.Chdir(orig) }) //nolint:errcheck

	got, err := DiscoverConfigFile("")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "/etc/bongo/bongo.hcl" {
		t.Errorf("got %q, want /etc/bongo/bongo.hcl", got)
	}
}

func TestDiscoverFlagTakesPriorityOverEnvAndCWD(t *testing.T) {
	dir := t.TempDir()

	flagFile := filepath.Join(dir, "flag.hcl")
	envFile := filepath.Join(dir, "env.hcl")
	cwdFile := filepath.Join(dir, "bongo.hcl")

	writeHCL(t, flagFile)
	writeHCL(t, envFile)
	writeHCL(t, cwdFile)

	t.Setenv(envVarConfig, envFile)

	orig, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { os.Chdir(orig) }) //nolint:errcheck

	got, err := DiscoverConfigFile(flagFile)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != flagFile {
		t.Errorf("got %q, want %q (flag should win)", got, flagFile)
	}
}

func TestDiscoverEnvTakesPriorityOverCWD(t *testing.T) {
	dir := t.TempDir()

	envFile := filepath.Join(dir, "env.hcl")
	cwdFile := filepath.Join(dir, "bongo.hcl")

	writeHCL(t, envFile)
	writeHCL(t, cwdFile)

	t.Setenv(envVarConfig, envFile)

	orig, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { os.Chdir(orig) }) //nolint:errcheck

	abs, _ := filepath.Abs(envFile)
	got, err := DiscoverConfigFile("")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if realpath(t, got) != realpath(t, abs) {
		t.Errorf("got %q, want %q (env should beat CWD)", got, abs)
	}
}
