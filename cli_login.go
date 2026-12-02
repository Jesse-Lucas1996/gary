package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const cliLoginPath = "/api/cli-login"

type cliLogin struct {
	node  string
	users []string

	mu       sync.Mutex
	attempts map[loginKey]*loginAttempt
}

type loginKey struct {
	user, runtime string
}

type loginAttempt struct {
	view   loginView
	cancel context.CancelFunc
	stdin  io.WriteCloser
}

type loginView struct {
	Status string `json:"status"`
	URL    string `json:"url,omitempty"`
	Code   string `json:"code,omitempty"`
}

func newCLILogin(node, users string) *cliLogin {
	if strings.TrimSpace(node) == "" || len(strings.Fields(users)) == 0 {
		return nil
	}
	return &cliLogin{node: strings.TrimSpace(node), users: strings.Fields(users), attempts: make(map[loginKey]*loginAttempt)}
}

func (l *cliLogin) allows(user string) bool {
	return l != nil && user != "" && (slices.Contains(l.users, "*") || slices.Contains(l.users, user))
}

func (l *cliLogin) available(o serveOpts, r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	return l.allows(sessionUser(o, r)) && (isHTTPS(r) || isLoopback(host))
}

func loginRuntime(runtime string) bool {
	return runtime == "claude" || runtime == "codex"
}

// The hub and the named node share this directory on the same host. Keep the
// CLIs' state separate from the host account's normal CLI configuration.
func cliProfileHome(node, user, runtime string) (string, error) {
	config, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	key := sha256.Sum256([]byte(node + "\x00" + user))
	return filepath.Join(config, "gary", "cli-profiles", hex.EncodeToString(key[:]), runtime), nil
}

func cliProfileEnv(home string) []string {
	env := []string{
		"HOME=" + home,
		"CODEX_HOME=" + filepath.Join(home, ".codex"),
		"CLAUDE_CONFIG_DIR=" + filepath.Join(home, ".claude"),
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
		"XDG_STATE_HOME=" + filepath.Join(home, ".local", "state"),
	}
	for _, name := range []string{"PATH", "LANG", "LC_ALL", "LC_CTYPE", "TERM", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	return env
}

const codexFileCredentials = `cli_auth_credentials_store="file"`
const cliProfileReady = "signed-in"

func signedInCLIProfile(home string) bool {
	_, err := os.Stat(filepath.Join(home, cliProfileReady))
	return err == nil
}

func (l *cliLogin) start(key loginKey) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if current := l.attempts[key]; current != nil && current.cancel != nil {
		return nil // a reload or second click can resume the existing attempt
	}
	home, err := cliProfileHome(l.node, key.user, key.runtime)
	if err != nil {
		return err
	}
	configDir := filepath.Join(home, map[string]string{"claude": ".claude", "codex": ".codex"}[key.runtime])
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	args := []string{"auth", "login"}
	if key.runtime == "codex" {
		args = []string{"login", "--device-auth", "-c", codexFileCredentials}
	}
	cmd := exec.CommandContext(ctx, key.runtime, args...)
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = home
	cmd.Env = append(cliProfileEnv(home), "BROWSER=/bin/true", "NO_COLOR=1", "TERM=dumb")
	attempt := &loginAttempt{view: loginView{Status: "starting"}, cancel: cancel}
	if key.runtime == "claude" {
		attempt.stdin, err = cmd.StdinPipe()
		if err != nil {
			cancel()
			return err
		}
	}
	output := &loginOutput{runtime: key.runtime, update: func(view loginView) {
		l.mu.Lock()
		defer l.mu.Unlock()
		if attempt.view.Status == "starting" {
			attempt.view = view
		}
	}}
	cmd.Stdout, cmd.Stderr = output, output
	if err := cmd.Start(); err != nil {
		cancel()
		if attempt.stdin != nil {
			attempt.stdin.Close()
		}
		return err
	}
	l.attempts[key] = attempt
	go func() {
		waitErr := cmd.Wait()
		var saved bool
		if waitErr == nil {
			saved = os.WriteFile(filepath.Join(home, cliProfileReady), nil, 0o600) == nil
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		status := "failed"
		switch {
		case saved:
			status = "complete"
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			status = "expired"
		case ctx.Err() != nil:
			status = "cancelled"
		}
		cancel()
		attempt.view = loginView{Status: status}
		attempt.cancel, attempt.stdin = nil, nil
	}()
	return nil
}

var (
	ansiLogin      = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
	claudeLoginURL = regexp.MustCompile(`(?m)^\s*(https://(?:claude\.ai|claude\.com)/oauth/authorize\?[^\s]+)\s*$`)
	claudeShortURL = regexp.MustCompile(`^[A-Za-z0-9_-]{32,128}$`)
	codexLoginCode = regexp.MustCompile(`(?m)^[ \t]*([A-Z0-9]{3,6}-[A-Z0-9]{3,6})[ \t\r]*\n`)
)

const codexLoginURL = "https://auth.openai.com/codex/device"

// Read only the provider's prompt. CLI output can contain error details or
// secrets, so never forward or log it.
type loginOutput struct {
	runtime string
	update  func(loginView)
	buffer  []byte
	done    bool
}

func (out *loginOutput) Write(p []byte) (int, error) {
	if out.done {
		return len(p), nil
	}
	const maxOutput = 16 << 10
	out.buffer = append(out.buffer, p[:min(len(p), maxOutput-len(out.buffer))]...)
	text := ansiLogin.ReplaceAllString(string(out.buffer), "")
	view := loginView{Status: "pending"}
	if out.runtime == "claude" {
		if match := claudeLoginURL.FindStringSubmatch(text); match != nil && strings.Contains(text, "Paste code here") {
			// Recent Claude Code versions print an opaque authorization handle
			// in place of the older OAuth query parameters.
			if link, err := url.Parse(match[1]); err == nil &&
				(link.Query().Get("state") != "" || claudeShortURL.MatchString(link.RawQuery)) {
				view.URL = match[1]
			}
		}
	} else if _, after, ok := strings.Cut(text, codexLoginURL); ok {
		if match := codexLoginCode.FindStringSubmatch(after); match != nil {
			view.URL, view.Code = codexLoginURL, match[1]
		}
	}
	if view.URL != "" {
		out.done, out.buffer = true, nil
		out.update(view)
	} else if len(out.buffer) == maxOutput {
		out.done, out.buffer = true, nil
	}
	return len(p), nil
}

func (l *cliLogin) register(mux *http.ServeMux, o serveOpts) {
	mux.Handle(cliLoginPath, http.NewCrossOriginProtection().Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !l.available(o, r) {
			writeErr(w, http.StatusForbidden, ErrUnauthorized)
			return
		}
		key := loginKey{user: sessionUser(o, r), runtime: r.URL.Query().Get("runtime")}
		if !loginRuntime(key.runtime) {
			writeErr(w, http.StatusBadRequest, errors.New("unknown CLI"))
			return
		}
		switch r.Method {
		case http.MethodGet:
		case http.MethodPost:
			mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if mediaType != "application/json" {
				writeErr(w, http.StatusUnsupportedMediaType, errors.New("expected JSON"))
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
			var in struct{ Action, Code string }
			if err := decode(r, &in); err != nil {
				writeErr(w, http.StatusBadRequest, errors.New("invalid sign-in request"))
				return
			}
			if in.Action == "start" {
				if err := l.start(key); err != nil {
					writeErr(w, http.StatusServiceUnavailable, errors.New("could not start the CLI sign-in"))
					return
				}
			} else if err := l.act(key, in.Action, in.Code); err != nil {
				writeErr(w, http.StatusBadRequest, err)
				return
			}
		default:
			writeErr(w, http.StatusMethodNotAllowed, errors.New("use GET or POST"))
			return
		}
		l.mu.Lock()
		view := loginView{Status: "idle"}
		attempt := l.attempts[key]
		if attempt != nil {
			view = attempt.view
		}
		l.mu.Unlock()
		if attempt == nil {
			if home, err := cliProfileHome(l.node, key.user, key.runtime); err == nil && signedInCLIProfile(home) {
				view.Status = "complete"
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(view)
	})))
}

func (l *cliLogin) act(key loginKey, action, code string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.attempts[key]
	if a == nil || a.cancel == nil {
		return errors.New("start a sign-in first")
	}
	switch action {
	case "cancel":
		a.view = loginView{Status: "cancelling"}
		a.cancel()
	case "submit":
		code = strings.TrimSpace(code)
		if a.stdin == nil || a.view.Status != "pending" {
			return errors.New("the CLI is not waiting for a code")
		}
		if len(code) == 0 || len(code) > 2048 || strings.ContainsFunc(code, func(r rune) bool { return r < 33 || r > 126 }) {
			return errors.New("enter the one-time code from Claude")
		}
		if _, err := io.WriteString(a.stdin, code+"\n"); err != nil {
			return errors.New("the CLI stopped waiting for the code")
		}
		a.view = loginView{Status: "finishing"}
	default:
		return errors.New("unknown sign-in action")
	}
	return nil
}

func useCLIProfile(cmd *exec.Cmd, sp *Spawn) error {
	if sp.ProfileUser == "" {
		return nil
	}
	home, err := cliProfileHome(sp.Node, sp.ProfileUser, runtimeOf(sp))
	if err != nil {
		return err
	}
	if !signedInCLIProfile(home) {
		return fmt.Errorf("CLI sign-in for %s has not completed on this node", sp.ProfileUser)
	}
	cmd.Env = cliProfileEnv(home)
	return nil
}
