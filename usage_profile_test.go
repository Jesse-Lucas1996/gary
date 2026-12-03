package main

import (
	"os"
	"path/filepath"
	"testing"
)

// The usage meter reads the CLI sign-in profile the agents run on (cli_login.go), not the host's old ~/.claude login
// (Jesse 2026-12-03: "usage is probably still reading the old way of Claude sign in").
func usageEnv(t *testing.T, node, user string) (cfg, home string) {
	t.Helper()
	cfg, home = t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	t.Setenv("GARY_CLI_LOGIN_NODE", node)
	t.Setenv("GARY_USAGE_USER", user)
	return
}

func write(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestUsageReadsAdminProfileLogin(t *testing.T) {
	_, home := usageEnv(t, "server", "")
	h, _ := cliProfileHome("server", "admin", "claude")
	profile := filepath.Join(h, ".claude", ".credentials.json")
	write(t, profile)
	write(t, filepath.Join(home, ".claude", ".credentials.json")) // the old host login is ignored when the profile exists
	if got := defaultUsageCredsPath(); got != profile {
		t.Fatalf("creds = %s, want the admin profile %s", got, profile)
	}
}

func TestUsageUserOverride(t *testing.T) {
	usageEnv(t, "server", "nick")
	h, _ := cliProfileHome("server", "nick", "claude")
	profile := filepath.Join(h, ".claude", ".credentials.json")
	write(t, profile)
	if got := defaultUsageCredsPath(); got != profile {
		t.Fatalf("creds = %s, want nick's profile", got)
	}
}

func TestUsageFallsBackToHostLogin(t *testing.T) {
	// no profile signed in yet, or CLI login off: the host login, as before
	for _, node := range []string{"server", ""} {
		_, home := usageEnv(t, node, "")
		if got, want := defaultUsageCredsPath(), filepath.Join(home, ".claude", ".credentials.json"); got != want {
			t.Fatalf("node %q: creds = %s, want %s", node, got, want)
		}
	}
}

func TestUsageExplicitClaudeConfigDirWins(t *testing.T) {
	usageEnv(t, "server", "")
	h, _ := cliProfileHome("server", "admin", "claude")
	write(t, filepath.Join(h, ".claude", ".credentials.json"))
	d := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", d)
	if got := defaultUsageCredsPath(); got != filepath.Join(d, ".credentials.json") {
		t.Fatalf("CLAUDE_CONFIG_DIR should win, got %s", got)
	}
}

func TestUsageHostileUserNameStaysInsideProfiles(t *testing.T) {
	cfg, _ := usageEnv(t, "server", "../../../etc")
	h := usageProfileHome("claude")
	rel, err := filepath.Rel(filepath.Join(cfg, "gary", "cli-profiles"), h)
	if err != nil || rel == ".." || filepath.IsAbs(rel) || len(rel) >= 2 && rel[:2] == ".." {
		t.Fatalf("profile home %s escaped the profiles dir", h)
	}
}

func TestCodexSessionsFromProfile(t *testing.T) {
	_, home := usageEnv(t, "server", "")
	h, _ := cliProfileHome("server", "admin", "codex")
	sessions := filepath.Join(h, ".codex", "sessions")
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := defaultCodexSessionsDir(); got != sessions {
		t.Fatalf("codex sessions = %s, want %s", got, sessions)
	}
	os.RemoveAll(sessions)
	if got := defaultCodexSessionsDir(); got != filepath.Join(home, ".codex", "sessions") {
		t.Fatalf("without a codex profile: %s", got)
	}
}
