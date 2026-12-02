package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestClaudeShortLoginPrompt(t *testing.T) {
	const link = "https://claude.ai/oauth/authorize?fixture_short_authorization_handle_0123456789"
	var prompted loginView
	output := &loginOutput{runtime: "claude", update: func(view loginView) { prompted = view }}
	output.Write([]byte("Open your browser to sign in.\n" + link + "\n"))
	if prompted.URL != "" {
		t.Fatal("sign-in link exposed before the CLI was ready for input")
	}
	output.Write([]byte("Paste code here if prompted > "))
	if prompted.Status != "pending" || prompted.URL != link {
		t.Fatal("short Claude sign-in link was not recognized")
	}
}

func TestCLILoginAllAccounts(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	users := testUsers(t, "owner", "test-password")
	h := hubHandler(testStore(t), serveOpts{
		api: true, token: testToken, users: users, cliLogin: newCLILogin("test-node", "*"),
	})
	get := func(user, path string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "https://gary.example"+path, nil)
		if user == "" {
			req.Header.Set("Authorization", "Bearer "+testToken)
		} else {
			cookie := newSession(users.sessionKey(testToken, user), user, time.Hour)
			req.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	// A user added after the hub starts can sign in without reconfiguring the hub.
	if err := users.setWithRole("new-account", "test-password", "guest"); err != nil {
		t.Fatal(err)
	}
	statusURL := cliLoginPath + "?runtime=claude"
	for _, name := range []string{"owner", "new-account"} {
		if w := get(name, statusURL); w.Code != http.StatusOK {
			t.Fatalf("sign-in unavailable to %s: HTTP %d", name, w.Code)
		}
	}
	if w := get("", statusURL); w.Code != http.StatusForbidden {
		t.Fatalf("token-only sign-in was accepted: HTTP %d", w.Code)
	}
	var state struct {
		Profiles []string `json:"cli_profile_users"`
	}
	w := get("owner", "/api/state")
	if err := json.Unmarshal(w.Body.Bytes(), &state); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || !slices.Equal(state.Profiles, []string{"new-account", "owner"}) {
		t.Fatalf("profile chooser did not list all accounts: %#v", state.Profiles)
	}
}

func TestCLILoginAndProfileClaim(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake CLIs use POSIX shell")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ANTHROPIC_API_KEY", "host-test-key")
	t.Setenv("OPENAI_API_KEY", "host-test-key")
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	scripts := map[string]string{
		"claude": `#!/bin/sh
test "$1 $2" = "auth login" && test -z "$ANTHROPIC_API_KEY" || exit 1
printf '%s\n' 'https://claude.ai/oauth/authorize?state=fixture'
printf 'Paste code here if prompted > '
IFS= read -r code
test "$code" = "fixture-code"
`,
		"codex": `#!/bin/sh
test "$1 $2" = "login --device-auth" && test -z "$OPENAI_API_KEY" || exit 1
printf '\033[1mhttps://auth.openai.com/codex/device\033[0m\n'
printf '   ABCD-EFGH\r\n'
exec sleep 30
`,
	}
	for name, script := range scripts {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	users := testUsers(t, "owner", "test-password")
	for _, name := range []string{"nick-test", "other"} {
		if err := users.setWithRole(name, "test-password", "guest"); err != nil {
			t.Fatal(err)
		}
	}
	s := testStore(t)
	l := newCLILogin("test-node", "nick-test other")
	h := hubHandler(s, serveOpts{api: true, token: testToken, users: users, cliLogin: l})
	request := func(user, method, path, body, site string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "https://gary.example"+path, strings.NewReader(body))
		if user != "" {
			session := newSession(users.sessionKey(testToken, user), user, time.Hour)
			req.AddCookie(&http.Cookie{Name: sessionCookie, Value: session})
		} else {
			req.Header.Set("Authorization", "Bearer "+testToken)
		}
		req.Header.Set("Content-Type", "application/json")
		if site != "" {
			req.Header.Set("Sec-Fetch-Site", site)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	login := func(user, provider, body string) (int, loginView) {
		t.Helper()
		method := http.MethodGet
		if body != "" {
			method = http.MethodPost
		}
		w := request(user, method, cliLoginPath+"?runtime="+provider, body, "")
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("sign-in response can be cached")
		}
		var view loginView
		if w.Code == http.StatusOK {
			if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
				t.Fatal(err)
			}
		}
		return w.Code, view
	}
	await := func(provider, status string) loginView {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		view, err := pollUntil(ctx, 3*time.Second, func() (*loginView, error) {
			_, view := login("nick-test", provider, "")
			if view.Status == status {
				return &view, nil
			}
			return nil, nil
		})
		if err != nil || view == nil {
			t.Fatalf("%s never reached %s: %v", provider, status, err)
		}
		return *view
	}
	t.Cleanup(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, attempt := range l.attempts {
			if attempt.cancel != nil {
				attempt.cancel()
			}
		}
	})
	for _, user := range []string{"", "owner"} {
		if code, _ := login(user, "claude", ""); code != http.StatusForbidden {
			t.Fatalf("sign-in exposed to %q: HTTP %d", user, code)
		}
	}
	if w := request("nick-test", http.MethodPost, cliLoginPath+"?runtime=claude", `{"action":"start"}`, "cross-site"); w.Code != http.StatusForbidden {
		t.Fatalf("cross-site request returned HTTP %d", w.Code)
	}
	for _, provider := range []string{"claude", "codex"} {
		if code, _ := login("nick-test", provider, `{"action":"start"}`); code != http.StatusOK {
			t.Fatalf("start %s: HTTP %d", provider, code)
		}
	}
	if view := await("claude", "pending"); view.URL != "https://claude.ai/oauth/authorize?state=fixture" || view.Code != "" {
		t.Fatalf("incorrect Claude prompt: %#v", view)
	}
	if view := await("codex", "pending"); view.URL != codexLoginURL || view.Code != "ABCD-EFGH" {
		t.Fatalf("incorrect Codex prompt: %#v", view)
	}
	if _, view := login("other", "codex", ""); view.Status != "idle" || view.URL != "" || view.Code != "" {
		t.Fatal("another account can see the sign-in prompt")
	}
	if code, _ := login("nick-test", "claude", `{"action":"submit","code":"fixture-code"}`); code != http.StatusOK {
		t.Fatalf("submit failed: HTTP %d", code)
	}
	if view := await("claude", "complete"); view.URL != "" || view.Code != "" {
		t.Fatal("completed sign-in still exposes a prompt")
	}
	if code, _ := login("nick-test", "codex", `{"action":"cancel"}`); code != http.StatusOK {
		t.Fatalf("cancel failed: HTTP %d", code)
	}
	await("codex", "cancelled")

	if err := s.Heartbeat("test-node", "test"); err != nil {
		t.Fatal(err)
	}
	spawn := `{"agent":"worker","node":"test-node","repo":"/project","runtime":"claude","profile_user":"nick-test"}`
	if w := request("nick-test", http.MethodPost, "/v1/spawn/profile", spawn, ""); w.Code != http.StatusForbidden {
		t.Fatalf("guest can assign a worker profile: HTTP %d", w.Code)
	}
	if w := request("owner", http.MethodPost, "/v1/spawn/profile", spawn, ""); w.Code != http.StatusOK {
		t.Fatalf("operator could not assign a worker profile: %s", w.Body)
	}
	w := request("", http.MethodPost, "/v1/nodes/claim", `{"node":"test-node"}`, "")
	if w.Code != http.StatusOK || string(bytes.TrimSpace(w.Body.Bytes())) != "null" {
		t.Fatal("a runner without profile support claimed a profile-bound job")
	}
	w = request("", http.MethodPost, "/v1/nodes/claim", `{"node":"test-node","cli_profiles":true}`, "")
	var sp Spawn
	if err := json.Unmarshal(w.Body.Bytes(), &sp); err != nil || sp.ProfileUser != "nick-test" {
		t.Fatalf("runner did not receive its profile owner: %#v (%v)", sp, err)
	}
	cmd := exec.Command("claude")
	if err := useCLIProfile(cmd, &sp); err != nil {
		t.Fatal(err)
	}
	home, err := cliProfileHome("test-node", "nick-test", "claude")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(cmd.Env, "HOME="+home) || slices.Contains(cmd.Env, "ANTHROPIC_API_KEY=host-test-key") {
		t.Fatal("worker did not use its own CLI profile")
	}
}
