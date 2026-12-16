package main

// gary bg: run a long command outside an agent's turn.
//
// A turn is one `claude -p` (or `codex exec`) process that the node reads to EOF,
// and new mail waits until it exits. An agent that waits for a long job inside
// its turn (a sleep-and-grep loop, or a harness background task, which keeps
// print mode alive until it ends) blocks its own inbox for the whole wait.
// `gary bg` starts the job fully detached from the turn — its own systemd user
// unit, no inherited pipe — and returns at once. When the job ends, for any
// reason, a small supervisor sends the agent one message with the result, so the
// agent can end its turn and pick the result up as mail.
//
// The supervisor reaches the REAL hub: agents' shells point HOME and XDG_* at a
// CLI profile, where a plain `gary` sees an empty local file. So the connection
// is resolved at launch from the passwd home (or $GARY_URL), never from the
// profile, and the token is read by the supervisor from the real token file; it
// is never put on a command line or in the message. Job files live in
// ~/.local/state/gary/bg/<id> (mode 0700; env and meta 0600).

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
)

const bgUsage = `usage:
  gary bg --as <agent> [--note "<what>"] -- <command...>   run detached; the result arrives as a message
  gary bg list [--json]                                      jobs and their state
  gary bg stop <id>                                          stop a job (only its own processes)`

// bgJob is a job's meta.json.
type bgJob struct {
	ID       string   `json:"id"`
	Agent    string   `json:"agent"`
	Note     string   `json:"note,omitempty"`
	Cmd      []string `json:"cmd"`
	Dir      string   `json:"dir"`
	Log      string   `json:"log"`
	Unit     string   `json:"unit,omitempty"`
	URL      string   `json:"url,omitempty"` // the hub, or "" for the local file below
	DB       string   `json:"db,omitempty"`
	Started  int64    `json:"started"`
	Ended    int64    `json:"ended,omitempty"`
	Status   string   `json:"status"` // starting | running | done | failed | stopped
	Exit     int      `json:"exit"`
	SupPID   int      `json:"supervisor_pid,omitempty"`
	PID      int      `json:"pid,omitempty"`
	Notified bool     `json:"notified,omitempty"`
	NotifyID int64    `json:"message_id,omitempty"`
	Error    string   `json:"error,omitempty"`
}

// realHome is the account's home from the passwd database, not $HOME (which an
// agent's CLI profile points somewhere else).
func realHome() string {
	if u, err := user.Current(); err == nil && u.HomeDir != "" {
		return u.HomeDir
	}
	h, _ := os.UserHomeDir()
	return h
}

func inProfile(path string) bool {
	return strings.Contains(filepath.ToSlash(path), "/gary/cli-profiles/")
}

// bgRoot is where jobs live. Overridable for tests.
var bgRoot = func() string { return filepath.Join(realHome(), ".local", "state", "gary", "bg") }

// realConn is c resolved for a process that will not share the caller's
// environment: a hub url if there is one, else the real database file (the one
// in the account's home whenever the caller's resolves into a CLI profile or
// doesn't exist). The token is deliberately not resolved here.
func realConn(c conn) (url, db string, err error) {
	url, err = HubURL(c.url)
	if err != nil || url != "" {
		return url, "", err
	}
	db, err = DBPath(c.db)
	if err != nil {
		return "", "", err
	}
	if c.db == "" && os.Getenv("GARY_DB") == "" {
		if _, statErr := os.Stat(db); inProfile(db) || statErr != nil {
			db = filepath.Join(realHome(), ".local", "share", "gary", "gary.db")
		}
	}
	return "", db, nil
}

func (j *bgJob) conn() conn { return conn{url: j.URL, db: j.DB} }

func (j *bgJob) dir() string { return filepath.Join(bgRoot(), j.ID) }

func (j *bgJob) save() error {
	b, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(j.dir(), "meta.json.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(j.dir(), "meta.json"))
}

func loadJob(id string) (*bgJob, error) {
	if id == "" || strings.ContainsAny(id, "/\\.") {
		return nil, fmt.Errorf("bad job id %q", id)
	}
	b, err := os.ReadFile(filepath.Join(bgRoot(), id, "meta.json"))
	if err != nil {
		return nil, fmt.Errorf("no job %s: %w", id, err)
	}
	var j bgJob
	if err := json.Unmarshal(b, &j); err != nil {
		return nil, fmt.Errorf("job %s: %w", id, err)
	}
	return &j, nil
}

func newJobID() string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return time.Now().Format("0102-150405") + "-" + hex.EncodeToString(b[:])
}

// bgCmd dispatches `gary bg ...`. raw is everything after "bg", untouched by
// reorder, so the command after "--" keeps its own flags.
func bgCmd(c conn, raw []string) error {
	head, command := raw, []string(nil)
	for i, a := range raw {
		if a == "--" {
			head, command = raw[:i], raw[i+1:]
			break
		}
	}
	if len(head) > 0 {
		switch head[0] {
		case "list":
			return bgList(head[1:])
		case "stop":
			if len(head) != 2 {
				return errors.New(bgUsage)
			}
			return bgStop(head[1])
		case "_run":
			if len(head) != 2 {
				return errors.New("usage: gary bg _run <id> (internal)")
			}
			return bgSupervise(head[1])
		}
	}
	var agent, note string
	for i := 0; i < len(head); i++ {
		a := head[i]
		val := func() (string, error) {
			if k, v, ok := strings.Cut(a, "="); ok && strings.HasPrefix(k, "-") {
				return v, nil
			}
			if i+1 >= len(head) {
				return "", fmt.Errorf("%s needs a value\n%s", a, bgUsage)
			}
			i++
			return head[i], nil
		}
		name, _, _ := strings.Cut(strings.TrimLeft(a, "-"), "=")
		var err error
		switch name {
		case "as":
			agent, err = val()
		case "note":
			note, err = val()
		case "db":
			c.db, err = val()
		case "url":
			c.url, err = val()
		case "token":
			c.token, err = val()
		default:
			return fmt.Errorf("unknown argument %q\n%s", a, bgUsage)
		}
		if err != nil {
			return err
		}
	}
	if agent == "" || len(command) == 0 {
		return errors.New(bgUsage)
	}
	return bgLaunch(c, agent, note, command)
}

func bgLaunch(c conn, agent, note string, command []string) error {
	url, db, err := realConn(c)
	if err != nil {
		return err
	}
	j := &bgJob{ID: newJobID(), Agent: agent, Note: note, Cmd: command, URL: url, DB: db,
		Started: time.Now().Unix(), Status: "starting"}
	// The result must be deliverable: check the agent on the hub the supervisor will use.
	if err := withTokenEnv(c.token, func() error {
		return j.conn().with(func(b Backend) error {
			agents, err := b.List()
			if err != nil {
				return err
			}
			for _, a := range agents {
				if a.Name == agent {
					return nil
				}
			}
			where := url
			if where == "" {
				where = db
			}
			return fmt.Errorf("agent %q is not registered on %s", agent, where)
		})
	}); err != nil {
		return err
	}
	if j.Dir, err = os.Getwd(); err != nil {
		return err
	}
	if err := os.MkdirAll(j.dir(), 0o700); err != nil {
		return err
	}
	_ = os.Chmod(bgRoot(), 0o700)
	j.Log = filepath.Join(j.dir(), "output.log")
	// The caller's environment, for the command only (0600: it can hold secrets).
	env := os.Environ()
	if c.token != "" {
		env = append(env, "GARY_TOKEN="+c.token) // a --token flag reaches the supervisor here, never argv
	}
	if err := os.WriteFile(filepath.Join(j.dir(), "env"), []byte(strings.Join(env, "\x00")), 0o600); err != nil {
		return err
	}
	if err := j.save(); err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if err := startDetached(j, self); err != nil {
		os.RemoveAll(j.dir())
		return err
	}
	fmt.Printf("bg %s started%s\nlog: %s\n", j.ID, unitNote(j), j.Log)
	fmt.Printf("When it ends, %s gets one message with the exit code and the last lines. End your turn now; don't wait or poll.\n", agent)
	return nil
}

func unitNote(j *bgJob) string {
	if j.Unit == "" {
		return ""
	}
	return " (unit " + j.Unit + ")"
}

// withTokenEnv makes a --token flag visible to ResolveToken for fn.
func withTokenEnv(tok string, fn func() error) error {
	if tok == "" {
		return fn()
	}
	old, had := os.LookupEnv("GARY_TOKEN")
	os.Setenv("GARY_TOKEN", tok)
	defer func() {
		if had {
			os.Setenv("GARY_TOKEN", old)
		} else {
			os.Unsetenv("GARY_TOKEN")
		}
	}()
	return fn()
}

// supervisorEnv is the supervisor's own environment: the real home, so the
// token file and the database resolve outside any CLI profile.
func supervisorEnv() []string {
	home := realHome()
	env := []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
	if v := os.Getenv("LANG"); v != "" {
		env = append(env, "LANG="+v)
	}
	return env
}

// startDetached starts `gary bg _run <id>` with nothing shared with the caller:
// a systemd user unit when there is one (its own cgroup, survives the turn),
// else a new session with every stdio on /dev/null.
func startDetached(j *bgJob, self string) error {
	if sr, err := exec.LookPath("systemd-run"); err == nil && os.Getenv("GARY_BG_NO_SYSTEMD") == "" {
		unit := "gary-bg-" + j.ID
		args := []string{"--user", "--unit", unit, "--collect", "--quiet",
			"--working-directory", j.Dir,
			"-p", "KillMode=mixed", "-p", "TimeoutStopSec=30min",
			"--description", "gary bg " + j.ID + " for " + j.Agent}
		for _, kv := range supervisorEnv() {
			args = append(args, "--setenv", kv)
		}
		args = append(args, "--", self, "bg", "_run", j.ID)
		cmd := exec.Command(sr, args...)
		cmd.Env = userBusEnv()
		cmd.Stdin = nil
		out, err := cmd.CombinedOutput()
		if err == nil {
			j.Unit = unit
			return j.save()
		}
		fmt.Fprintf(os.Stderr, "gary bg: systemd-run failed (%v: %s); starting it as a detached process\n",
			err, strings.TrimSpace(string(out)))
	}
	devnull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer devnull.Close()
	cmd := exec.Command(self, "bg", "_run", j.ID)
	cmd.Dir = j.Dir
	cmd.Env = supervisorEnv()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, devnull, devnull
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// userBusEnv lets systemctl/systemd-run find the user manager from a shell that
// lost XDG_RUNTIME_DIR (agents' shells do).
func userBusEnv() []string {
	env := os.Environ()
	run := fmt.Sprintf("/run/user/%d", os.Getuid())
	if os.Getenv("XDG_RUNTIME_DIR") == "" {
		env = append(env, "XDG_RUNTIME_DIR="+run)
	}
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		env = append(env, "DBUS_SESSION_BUS_ADDRESS=unix:path="+run+"/bus")
	}
	return env
}

// bgSupervise is the unit's main process: run the command, then report.
func bgSupervise(id string) error {
	j, err := loadJob(id)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer stop()
	return superviseJob(ctx, j, 6*time.Hour)
}

// superviseJob runs j's command; ctx ending means "stop". Then it sends the one
// message, retrying for up to retryFor while the hub is unreachable.
func superviseJob(ctx context.Context, j *bgJob, retryFor time.Duration) error {
	envRaw, err := os.ReadFile(filepath.Join(j.dir(), "env"))
	if err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(j.dir(), "env")) // (read once: the caller's secrets don't outlive the start)
	env := strings.Split(string(envRaw), "\x00")
	for _, kv := range env { // a token the caller had in its env (or as --token) is the supervisor's too
		if strings.HasPrefix(kv, "GARY_TOKEN=") {
			os.Setenv("GARY_TOKEN", strings.TrimPrefix(kv, "GARY_TOKEN="))
		}
	}
	logf, err := os.OpenFile(j.Log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	devnull, _ := os.Open(os.DevNull)
	cmd := exec.Command(j.Cmd[0], j.Cmd[1:]...)
	cmd.Dir, cmd.Env = j.Dir, env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	start := time.Now()
	j.SupPID = os.Getpid()
	stopped := false
	if err := cmd.Start(); err != nil {
		j.Status, j.Exit, j.Error = "failed", 127, err.Error()
		fmt.Fprintf(logf, "gary bg: could not start %q: %v\n", j.Cmd[0], err)
	} else {
		j.Status, j.PID = "running", cmd.Process.Pid
		_ = j.save()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		var werr error
		select {
		case werr = <-done:
		case <-ctx.Done():
			stopped = true
			pg := -cmd.Process.Pid // the job's own process group, nothing else
			_ = syscall.Kill(pg, syscall.SIGTERM)
			select {
			case werr = <-done:
			case <-time.After(10 * time.Second):
				_ = syscall.Kill(pg, syscall.SIGKILL)
				werr = <-done
			}
		}
		j.Exit = exitCode(werr)
		switch {
		case stopped:
			j.Status = "stopped"
		case j.Exit == 0:
			j.Status = "done"
		default:
			j.Status = "failed"
		}
	}
	if devnull != nil {
		devnull.Close()
	}
	logf.Close()
	j.Ended = time.Now().Unix()
	_ = j.save()

	body := bgMessage(j, time.Since(start))
	deadline := time.Now().Add(retryFor)
	wait := 2 * time.Second
	for {
		var id int64
		err = j.conn().with(func(b Backend) error {
			var e error
			id, e = b.SendMsg(Outgoing{From: j.Agent, To: j.Agent, Body: body})
			return e
		})
		if err == nil {
			j.Notified, j.NotifyID = true, id
			return j.save()
		}
		if errors.Is(err, ErrGuard) || time.Now().After(deadline) {
			j.Error = "notify: " + err.Error()
			_ = j.save()
			return err
		}
		time.Sleep(wait) // (a stop arriving now is ignored: the job is already over, the message still goes)
		if wait < time.Minute {
			wait *= 2
		}
	}
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return ee.ExitCode()
	}
	return -1
}

// bgMessage is the one message a job sends: what, how it ended, the log path and
// its last lines. Never the environment.
func bgMessage(j *bgJob, took time.Duration) string {
	what := j.Note
	if what == "" {
		what = strings.Join(j.Cmd, " ")
	}
	verb := map[string]string{"done": "finished OK", "failed": "FAILED", "stopped": "was STOPPED"}[j.Status]
	if verb == "" {
		verb = j.Status
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "gary bg %s %s: %s\n", j.ID, verb, oneline(what))
	fmt.Fprintf(&sb, "exit %d after %s, in %s\n", j.Exit, took.Round(time.Second), j.Dir)
	if j.Error != "" {
		fmt.Fprintf(&sb, "error: %s\n", j.Error)
	}
	fmt.Fprintf(&sb, "log: %s\n", j.Log)
	if tail := tailLines(j.Log, 20, 4000); tail != "" {
		sb.WriteString("last lines:\n")
		sb.WriteString(tail)
	} else {
		sb.WriteString("(no output)")
	}
	return sb.String()
}

// tailLines returns the last n lines of a file, at most max bytes.
func tailLines(path string, n, max int) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return ""
	}
	size := st.Size()
	off := size - int64(max)
	if off < 0 {
		off = 0
	}
	buf := make([]byte, size-off)
	if _, err := f.ReadAt(buf, off); err != nil && len(buf) == 0 {
		return ""
	}
	s := strings.TrimRight(string(buf), "\n")
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	if off > 0 && len(lines) > 1 {
		lines = lines[1:] // the first one is cut
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n") + "\n"
}

// alive reports whether a job's supervisor still runs.
func (j *bgJob) alive() bool {
	if j.Status != "starting" && j.Status != "running" {
		return false
	}
	if j.Unit != "" {
		out, _ := systemctl("is-active", j.Unit)
		return strings.TrimSpace(out) == "active" || strings.TrimSpace(out) == "activating" ||
			strings.TrimSpace(out) == "deactivating"
	}
	return j.SupPID > 0 && syscall.Kill(j.SupPID, 0) == nil
}

func systemctl(args ...string) (string, error) {
	cmd := exec.Command("systemctl", append([]string{"--user"}, args...)...)
	cmd.Env = userBusEnv()
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func listJobs() ([]*bgJob, error) {
	ents, err := os.ReadDir(bgRoot())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var jobs []*bgJob
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		if j, err := loadJob(e.Name()); err == nil {
			if !j.alive() && (j.Status == "starting" || j.Status == "running") {
				j.Status = "lost" // the supervisor died without reporting (killed hard, machine reboot)
			}
			jobs = append(jobs, j)
		}
	}
	sort.Slice(jobs, func(a, b int) bool { return jobs[a].Started > jobs[b].Started })
	return jobs, nil
}

func bgList(args []string) error {
	jsonOut := false
	for _, a := range args {
		if a == "--json" || a == "-json" {
			jsonOut = true
		} else {
			return errors.New(bgUsage)
		}
	}
	jobs, err := listJobs()
	if err != nil {
		return err
	}
	if jsonOut {
		if jobs == nil {
			jobs = []*bgJob{}
		}
		return writeJSON(jobs)
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tAGENT\tSTATUS\tEXIT\tSTARTED\tNOTE")
	for _, j := range jobs {
		exit := "-"
		if j.Ended != 0 {
			exit = fmt.Sprint(j.Exit)
		}
		what := j.Note
		if what == "" {
			what = strings.Join(j.Cmd, " ")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", j.ID, j.Agent, j.Status, exit, ago(j.Started), oneline(what))
	}
	return tw.Flush()
}

// bgStop ends one job: SIGTERM to its supervisor only, which stops the job's own
// process group and still sends the message ("was STOPPED").
func bgStop(id string) error {
	j, err := loadJob(id)
	if err != nil {
		return err
	}
	if !j.alive() {
		return fmt.Errorf("job %s is not running (%s)", id, j.Status)
	}
	if j.Unit != "" {
		// KillMode=mixed: only the supervisor gets SIGTERM, then it stops the job
		if out, err := systemctl("kill", "--signal=SIGTERM", "--kill-whom=main", j.Unit); err != nil {
			return fmt.Errorf("stop %s: %v: %s", j.Unit, err, strings.TrimSpace(out))
		}
	} else if err := syscall.Kill(j.SupPID, syscall.SIGTERM); err != nil {
		return fmt.Errorf("stop %s: %w", id, err)
	}
	fmt.Printf("stopping bg %s; %s gets the message when it has stopped\n", id, j.Agent)
	return nil
}
