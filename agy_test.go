package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeAgy puts a stub `agy` first on PATH. It records its cwd, stdin and argv
// and prints stream (the JSONL a real agy would). No real agent ever runs.
func fakeAgy(t *testing.T, stream string, exit int) (record string) {
	t.Helper()
	dir := t.TempDir()
	record = filepath.Join(dir, "record")
	out := filepath.Join(dir, "stream")
	if err := os.WriteFile(out, []byte(stream), 0o644); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\n{\n  echo \"CWD=$PWD\"\n  for a in \"$@\"; do echo \"ARG=$a\"; done\n} >> %q\ncat %q\nexit %d\n", record, out, exit)
	if err := os.WriteFile(filepath.Join(dir, "agy"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return record
}

const agyOK = `{"event":"init","conversation_id":"abc","init":{}}
{"event":"step_update","step_update":{"state":"ACTIVE","step_type":"tool","tool_name":"read_file"}}
{"event":"result","result":{"conversation_id":"abc","status":"SUCCESS","response":"answer"}}
`

func agyRunner(t *testing.T) *runner {
	return &runner{b: testStore(t), node: "n1", claudeBin: "/nonexistent/claude", running: map[string]bool{}}
}

func TestAgyFreshTurn(t *testing.T) {
	record := fakeAgy(t, agyOK, 0)
	repo := t.TempDir()
	sp := &Spawn{ID: 1, Agent: "coder", Node: "n1", Repo: repo, Runtime: "agy", PermissionMode: "acceptEdits", Model: "pro", Prompt: "be terse"}
	var steps []string
	out, conv, err := agyRunner(t).turn(context.Background(), sp, "", []Message{{From: "planner", Body: "make a file"}},
		func(s string) { steps = append(steps, s) })
	if err != nil {
		t.Fatal(err)
	}
	if out != "answer" || conv != "abc" {
		t.Fatalf("got result %q conversation %q", out, conv)
	}
	if len(steps) != 1 || steps[0] != "read_file" {
		t.Fatalf("steps: %v", steps)
	}
	b, _ := os.ReadFile(record)
	got := string(b)
	for _, want := range []string{
		"CWD=" + repo, "ARG=--mode\nARG=accept-edits", "ARG=--model\nARG=pro", "ARG=--effort\nARG=medium",
		"ARG=--disable-slash-commands", "ARG=--output-format\nARG=stream-json",
		"ARG=--print=You are the gary agent \"coder\"", "be terse", "make a file",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("invocation missing %q\ngot:\n%s", want, got)
		}
	}
	if strings.Contains(got, "--conversation") || strings.Contains(got, "bypass") {
		t.Errorf("a fresh default turn must not resume or bypass:\n%s", got)
	}
}

func TestAgyResumeSkipsSystemPrompt(t *testing.T) {
	record := fakeAgy(t, agyOK, 0)
	sp := &Spawn{ID: 1, Agent: "coder", Node: "n1", Repo: t.TempDir(), Runtime: "agy", PermissionMode: "acceptEdits"}
	if _, _, err := agyRunner(t).turn(context.Background(), sp, "conv-9", []Message{{From: "p", Body: "more"}}, func(string) {}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(record)
	got := string(b)
	if !strings.Contains(got, "ARG=--conversation\nARG=conv-9") {
		t.Errorf("resume must pass --conversation:\n%s", got)
	}
	if strings.Contains(got, "You are the gary agent") || strings.Contains(got, "--model") {
		t.Errorf("resume must not repeat the framing, and no model was set:\n%s", got)
	}
}

func TestAgyModes(t *testing.T) {
	for pm, want := range map[string]string{"plan": "ARG=--mode\nARG=plan\n", "default": "ARG=--mode\nARG=accept-edits\n", "": "ARG=--mode\nARG=accept-edits\n", "bypassPermissions": "ARG=--dangerously-skip-permissions\n"} {
		record := fakeAgy(t, agyOK, 0)
		sp := &Spawn{Agent: "c", Node: "n1", Repo: t.TempDir(), Runtime: "agy", PermissionMode: pm}
		if _, _, err := agyRunner(t).turn(context.Background(), sp, "", []Message{{From: "p", Body: "x"}}, func(string) {}); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(record)
		if !strings.Contains(string(b), want) {
			t.Errorf("%q: want %q\n%s", pm, want, b)
		}
		if pm == "bypassPermissions" && (strings.Contains(string(b), "--mode") || strings.Contains(string(b), "bypass\n")) {
			t.Errorf("bypass must use only --dangerously-skip-permissions, never --mode:\n%s", b)
		}
		if pm != "bypassPermissions" && strings.Contains(string(b), "--dangerously-skip-permissions") {
			t.Errorf("%q must not skip permissions:\n%s", pm, b)
		}
	}
	record := fakeAgy(t, agyOK, 0)
	sp := &Spawn{Agent: "c", Node: "n1", Repo: t.TempDir(), Runtime: "agy", PermissionMode: "dontAsk"}
	if _, _, err := agyRunner(t).turn(context.Background(), sp, "", []Message{{From: "p", Body: "x"}}, func(string) {}); err == nil {
		t.Fatal("an unknown permission mode must be refused, not widened")
	}
	if b, _ := os.ReadFile(record); len(b) != 0 {
		t.Fatalf("agy must not run on a refused mode:\n%s", b)
	}
}

func TestAgyRefusesProfileUser(t *testing.T) {
	record := fakeAgy(t, agyOK, 0)
	sp := &Spawn{Agent: "c", Node: "n1", Repo: t.TempDir(), Runtime: "agy", ProfileUser: "nick"}
	if _, _, err := agyRunner(t).turn(context.Background(), sp, "", []Message{{From: "p", Body: "x"}}, func(string) {}); err == nil {
		t.Fatal("agy with a profile_user must fail, not fall back to the node's account")
	}
	if b, _ := os.ReadFile(record); len(b) != 0 {
		t.Fatalf("agy must not run:\n%s", b)
	}
}

func TestAgyFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		stream string
		exit   int
		want   string
	}{
		"failed status": {`{"event":"init","conversation_id":"abc"}
{"event":"result","result":{"conversation_id":"abc","status":"ERROR","response":"secret-token-123"}}
`, 0, "status ERROR"},
		"no result":    {`{"event":"init","conversation_id":"abc","init":{}}` + "\n", 0, "without a result"},
		"nonzero exit": {agyOK, 3, "agy: exit status 3"},
		"garbage only": {"not json\n", 0, "without a result"},
		"denied, empty response": {`{"event":"result","result":{"status":"SUCCESS","response":"","denied_actions":[{"action":"read_file"}],"conversation_id":"abc"}}
`, 0, "empty response; denied actions: read_file"},
		"empty response": {`{"event":"result","result":{"status":"SUCCESS","response":"  ","conversation_id":"abc"}}
`, 0, "empty response"},
		"empty response and nonzero exit": {`{"event":"result","result":{"status":"SUCCESS","response":"","denied_actions":[{"action":"read_file"}],"conversation_id":"abc"}}
`, 1, "denied actions: read_file"},
		"no conversation id": {`{"event":"result","result":{"status":"SUCCESS","response":"answer"}}
`, 0, "no conversation id"},
	} {
		t.Run(name, func(t *testing.T) {
			fakeAgy(t, tc.stream, tc.exit)
			sp := &Spawn{Agent: "c", Node: "n1", Repo: t.TempDir(), Runtime: "agy", PermissionMode: "acceptEdits"}
			out, _, err := agyRunner(t).turn(context.Background(), sp, "", []Message{{From: "p", Body: "secret-prompt-456"}}, func(string) {})
			if err == nil || !strings.Contains(err.Error(), tc.want) || out != "" {
				t.Fatalf("got %q, %v; want error containing %q", out, err, tc.want)
			}
			if strings.Contains(err.Error(), "secret-") {
				t.Fatalf("error echoes raw input or output: %v", err)
			}
		})
	}
}

// A resumed turn whose result omits the conversation id keeps the one it had.
func TestAgyResumeWithoutConversationID(t *testing.T) {
	fakeAgy(t, `{"event":"result","result":{"status":"SUCCESS","response":"answer"}}`+"\n", 0)
	sp := &Spawn{Agent: "c", Node: "n1", Repo: t.TempDir(), Runtime: "agy", PermissionMode: "acceptEdits"}
	out, conv, err := agyRunner(t).turn(context.Background(), sp, "conv-9", []Message{{From: "p", Body: "x"}}, func(string) {})
	if err != nil || out != "answer" || conv != "conv-9" {
		t.Fatalf("got %q %q %v", out, conv, err)
	}
}

func TestReadAgyStream(t *testing.T) {
	var steps []string
	res := readAgyStream(strings.NewReader(`garbage
{"event":"init","conversation_id":"c1","init":{}}
{"event":"step_update","step_update":{"state":"DONE","step_type":"tool","tool_name":"ignored"}}
{"event":"step_update","step_update":{"state":"ACTIVE","step_type":"tool","tool_name":"read_file"}}
{"event":"step_update","step_update":{"state":"ACTIVE","step_type":"thinking"}}
{"event":"result","result":{"status":"SUCCESS","response":"hi"}}`), func(s string) { steps = append(steps, s) })
	if !res.found || res.status != "SUCCESS" || res.response != "hi" || res.conversation != "c1" {
		t.Fatalf("%+v", res)
	}
	if strings.Join(steps, ",") != "read_file,thinking" {
		t.Fatalf("steps: %v", steps)
	}
	den := readAgyStream(strings.NewReader(`{"event":"result","result":{"status":"SUCCESS","response":"","denied_actions":[{"action":"read_file"}],"conversation_id":"abc"}}`), func(string) {})
	if len(den.denied) != 1 || den.denied[0] != "read_file" || den.conversation != "abc" {
		t.Fatalf("%+v", den)
	}
	if got := readAgyStream(strings.NewReader(`{"event":"init","init":{"conversation_id":"nested"}}`), func(string) {}); got.found || got.conversation != "nested" {
		t.Fatalf("no result must read as not found: %+v", got)
	}
}

func TestSpawnAgyRuntime(t *testing.T) {
	s := testStore(t)
	if err := s.Heartbeat("n1", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Spawn(SpawnSpec{Agent: "a", Node: "n1", Repo: "/tmp", Runtime: "agy", ProfileUser: "nick"}); !errors.Is(err, ErrGuard) {
		t.Fatalf("agy + profile_user must be an ErrGuard, got %v", err)
	}
	if _, err := s.Spawn(SpawnSpec{Agent: "a", Node: "n1", Repo: "/tmp", Runtime: "agy"}); err != nil {
		t.Fatal(err)
	}
	if sp, err := s.ClaimSpawn("n1"); err != nil || sp == nil || sp.Runtime != "agy" {
		t.Fatalf("claimed %+v, %v", sp, err)
	}
}

func TestSpawnAgyProfileRefusedOverHTTP(t *testing.T) {
	c, s := testHub(t)
	if err := s.Heartbeat("n1", "test"); err != nil {
		t.Fatal(err)
	}
	_, err := c.Spawn(SpawnSpec{Agent: "a", Node: "n1", Repo: "/tmp", Runtime: "agy", ProfileUser: "nick"})
	if !errors.Is(err, ErrGuard) || !strings.Contains(err.Error(), "agy") {
		t.Fatalf("want ErrGuard naming agy, got %v", err)
	}
	if _, err := c.Spawn(SpawnSpec{Agent: "a", Node: "n1", Repo: "/tmp", Runtime: "agy"}); err != nil {
		t.Fatal(err)
	}
}

// A node with no Claude Code runs an agy agent end to end: message, turn,
// conversation kept, reply routed back, then a reset starting a fresh one.
func TestNodeRunsAgyWithoutClaude(t *testing.T) {
	record := fakeAgy(t, agyOK, 0)
	s := testStore(t)
	mustReg(t, s, "planner")
	repo := t.TempDir()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runNode(ctx, s, "n1", "/nonexistent/claude", time.Minute) }()
	eventually(t, "node heartbeat", func() bool { n, _ := s.Nodes(); return len(n) == 1 })

	if _, err := s.Spawn(SpawnSpec{Agent: "coder", Node: "n1", Repo: repo, Runtime: "agy"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "agent registered by node", func() bool {
		agents, _ := s.List()
		for _, a := range agents {
			if a.Name == "coder" && a.Node == "n1" {
				return true
			}
		}
		return false
	})
	send := func(want int) {
		t.Helper()
		if _, err := s.Send("planner", "coder", "work", true); err != nil {
			t.Fatal(err)
		}
		eventually(t, "reply", func() bool { m, _ := s.Inbox("planner"); return len(m) == want })
	}
	send(1)
	if msgs, _ := s.Inbox("planner"); msgs[0].Body != "answer" || msgs[0].ExpectsReply {
		t.Fatalf("reply: %+v", msgs[0])
	}
	eventually(t, "conversation stored", func() bool { sp, _ := s.Spawns(1); return len(sp) == 1 && sp[0].SessionID == "abc" })

	send(2) // resumes
	if b, _ := os.ReadFile(record); strings.Count(string(b), "ARG=--conversation\nARG=abc\n") != 1 {
		t.Fatalf("second turn must resume exactly once:\n%s", b)
	}
	if err := s.ResetSession("coder"); err != nil {
		t.Fatal(err)
	}
	send(3) // fresh again
	b, _ := os.ReadFile(record)
	if strings.Count(string(b), "--conversation") != 1 || strings.Count(string(b), "You are the gary agent") != 2 {
		t.Fatalf("after a reset the turn must start a new conversation:\n%s", b)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("runNode did not exit")
	}
}
