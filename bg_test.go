package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// bgTestJob makes a job in a temp bg root against a temp database with agent "w".
func bgTestJob(t *testing.T, cmd []string, note string) (*bgJob, string) {
	t.Helper()
	root := t.TempDir()
	old := bgRoot
	bgRoot = func() string { return root }
	t.Cleanup(func() { bgRoot = old })
	db := filepath.Join(t.TempDir(), "hub.db")
	s, err := Open(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterAgent(AgentSpec{Name: "w"}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	j := &bgJob{ID: newJobID(), Agent: "w", Note: note, Cmd: cmd, Dir: t.TempDir(), DB: db,
		Started: time.Now().Unix(), Status: "starting"}
	if err := os.MkdirAll(j.dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	j.Log = filepath.Join(j.dir(), "output.log")
	env := append(os.Environ(), "BG_SECRET=hunter2")
	if err := os.WriteFile(filepath.Join(j.dir(), "env"), []byte(strings.Join(env, "\x00")), 0o600); err != nil {
		t.Fatal(err)
	}
	return j, db
}

func bgInbox(t *testing.T, db string) []Message {
	t.Helper()
	s, err := Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ms, err := s.Inbox("w")
	if err != nil {
		t.Fatal(err)
	}
	return ms
}

func TestBgSuccessSendsOneMessageWithTail(t *testing.T) {
	j, db := bgTestJob(t, []string{"sh", "-c", `for i in $(seq 1 30); do echo line$i; done; echo "secret=$BG_SECRET" >/dev/null`}, "count to 30")
	if err := superviseJob(context.Background(), j, time.Second); err != nil {
		t.Fatal(err)
	}
	ms := bgInbox(t, db)
	if len(ms) != 1 {
		t.Fatalf("want 1 message, got %d", len(ms))
	}
	b := ms[0].Body
	for _, want := range []string{"finished OK", "count to 30", "exit 0", "log: " + j.Log, "line30", "line11"} {
		if !strings.Contains(b, want) {
			t.Errorf("message lacks %q:\n%s", want, b)
		}
	}
	if strings.Contains(b, "line10\n") || strings.Contains(b, "hunter2") {
		t.Errorf("message has more than 20 lines or the env:\n%s", b)
	}
	if ms[0].From != "w" || ms[0].ExpectsReply {
		t.Errorf("message from %q expects_reply %v", ms[0].From, ms[0].ExpectsReply)
	}
	got, _ := loadJob(j.ID)
	if got.Status != "done" || !got.Notified || got.Ended == 0 {
		t.Errorf("meta %+v", got)
	}
}

func TestBgFailureAndMissingCommand(t *testing.T) {
	j, db := bgTestJob(t, []string{"sh", "-c", "echo boom >&2; exit 3"}, "")
	if err := superviseJob(context.Background(), j, time.Second); err != nil {
		t.Fatal(err)
	}
	ms := bgInbox(t, db)
	if len(ms) != 1 || !strings.Contains(ms[0].Body, "FAILED") || !strings.Contains(ms[0].Body, "exit 3") ||
		!strings.Contains(ms[0].Body, "boom") {
		t.Fatalf("failure message: %+v", ms)
	}
	j2, db2 := bgTestJob(t, []string{"/no/such/thing"}, "ghost")
	if err := superviseJob(context.Background(), j2, time.Second); err != nil {
		t.Fatal(err)
	}
	ms = bgInbox(t, db2)
	if len(ms) != 1 || !strings.Contains(ms[0].Body, "exit 127") {
		t.Fatalf("missing command message: %+v", ms)
	}
}

func TestBgStopKillsOnlyTheJobAndStillReports(t *testing.T) {
	// the job leaves a grandchild in its group; a stop must end both
	j, db := bgTestJob(t, []string{"sh", "-c", "sleep 60 & echo started; wait"}, "long")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- superviseJob(ctx, j, time.Second) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, _ := os.ReadFile(j.Log); strings.Contains(string(b), "started") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	start := time.Now()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 9*time.Second {
		t.Errorf("stop took %s", time.Since(start))
	}
	ms := bgInbox(t, db)
	if len(ms) != 1 || !strings.Contains(ms[0].Body, "was STOPPED") {
		t.Fatalf("stop message: %+v", ms)
	}
	got, _ := loadJob(j.ID)
	if got.Status != "stopped" {
		t.Errorf("status %q", got.Status)
	}
}

func TestBgRetriesUntilTheHubIsBack(t *testing.T) {
	j, db := bgTestJob(t, []string{"true"}, "retry")
	real := j.DB
	j.DB = filepath.Join(t.TempDir(), "hubdir", filepath.Base(real))
	// a path whose parent is a file can't be opened: the first sends fail
	if err := os.WriteFile(filepath.Dir(j.DB), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(2500 * time.Millisecond)
		os.Remove(filepath.Dir(j.DB))
		os.Symlink(filepath.Dir(real), filepath.Dir(j.DB)) // the hub is back: the same file
	}()
	if err := superviseJob(context.Background(), j, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	if ms := bgInbox(t, db); len(ms) != 1 {
		t.Fatalf("want 1 message after retries, got %d", len(ms))
	}
}

func TestBgRealConnIgnoresCLIProfile(t *testing.T) {
	prof := filepath.Join(t.TempDir(), "gary", "cli-profiles", "abc", "claude")
	t.Setenv("HOME", prof)
	t.Setenv("XDG_DATA_HOME", filepath.Join(prof, ".local", "share"))
	t.Setenv("GARY_URL", "")
	t.Setenv("GARY_DB", "")
	url, db, err := realConn(conn{})
	if err != nil {
		t.Fatal(err)
	}
	if url != "" || inProfile(db) || db != filepath.Join(realHome(), ".local", "share", "gary", "gary.db") {
		t.Fatalf("realConn from a profile = %q %q", url, db)
	}
	t.Setenv("GARY_URL", "127.0.0.1:4777")
	if url, _, _ := realConn(conn{}); url != "http://127.0.0.1:4777" {
		t.Fatalf("hub url %q", url)
	}
	t.Setenv("GARY_URL", "")
	if _, db, _ := realConn(conn{db: "/x/y.db"}); db != "/x/y.db" {
		t.Fatalf("explicit --db ignored: %q", db)
	}
}

func TestBgArgsAndTail(t *testing.T) {
	if err := bgCmd(conn{}, []string{"--as", "x"}); err == nil {
		t.Error("no command accepted")
	}
	if err := bgCmd(conn{}, []string{"--bogus", "1", "--", "true"}); err == nil {
		t.Error("unknown flag accepted")
	}
	if _, err := loadJob("../etc"); err == nil {
		t.Error("path in job id accepted")
	}
	p := filepath.Join(t.TempDir(), "log")
	os.WriteFile(p, []byte(strings.Repeat("abcdefghij\n", 1000)), 0o600)
	tail := tailLines(p, 20, 4000)
	if n := strings.Count(tail, "\n"); n != 20 || !strings.HasPrefix(tail, "abcdefghij") {
		t.Errorf("tail %d lines: %q", n, tail[:30])
	}
}
