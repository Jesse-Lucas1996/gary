package main

import (
	"fmt"
	"net/http"
	"testing"
)

// stepAgent registers an agent with a running spawn and returns the spawn id.
func stepAgent(t *testing.T, b Backend, name string) int64 {
	t.Helper()
	if err := b.RegisterOn(name, "", ""); err != nil {
		t.Fatal(err)
	}
	id, err := b.Spawn(SpawnSpec{Agent: name, Node: "box", Repo: "/tmp", Force: true})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func stepsOf(t *testing.T, b Backend, agent string) []StepEntry {
	t.Helper()
	got, err := b.Steps(agent, 0)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestStepsRecordedNewestFirst(t *testing.T) {
	s := testStore(t)
	id := stepAgent(t, s, "w")
	live := Activity{TurnMsg: 7, TurnFrom: "orch", TurnStarted: 100}
	for i, step := range []string{"starting claude", "Read: a.go", "thinking", "Bash: go test ./..."} {
		live.Step, live.StepAt = step, int64(101+i)
		if err := s.SetActivity(id, live); err != nil {
			t.Fatal(err)
		}
	}
	got := stepsOf(t, s, "w")
	if len(got) != 4 || got[0].Step != "Bash: go test ./..." || got[3].Step != "starting claude" {
		t.Fatalf("want 4 steps newest first, got %+v", got)
	}
	if got[0].Kind != "step" || got[0].TurnMsg != 7 || got[0].At != 104 || got[0].SpawnID != id || got[0].Agent != "w" {
		t.Fatalf("step fields: %+v", got[0])
	}
}

func TestStepsSkipIdleAndRepeats(t *testing.T) {
	s := testStore(t)
	id := stepAgent(t, s, "w")
	a := Activity{TurnMsg: 1, Step: "thinking", StepAt: 10}
	for range 3 {
		if err := s.SetActivity(id, a); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetActivity(id, Activity{}); err != nil { // going idle adds nothing
		t.Fatal(err)
	}
	if got := stepsOf(t, s, "w"); len(got) != 1 {
		t.Fatalf("a repeated step and going idle should leave one row, got %+v", got)
	}
	// The same step in a new turn is a new row.
	if err := s.SetActivity(id, Activity{TurnMsg: 2, Step: "thinking", StepAt: 20}); err != nil {
		t.Fatal(err)
	}
	if got := stepsOf(t, s, "w"); len(got) != 2 {
		t.Fatalf("same step, new turn: want 2 rows, got %+v", got)
	}
}

func TestStepsRecordTurnEnd(t *testing.T) {
	s := testStore(t)
	id := stepAgent(t, s, "w")
	if err := s.SetActivity(id, Activity{TurnMsg: 1, Step: "Bash: make", StepAt: 10}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetActivity(id, Activity{LastTurnAt: 50, LastTurnSecs: 40, LastResult: "All green.\nDetails below", LastFailed: false}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetActivity(id, Activity{LastTurnAt: 90, LastResult: "boom", LastFailed: true}); err != nil {
		t.Fatal(err)
	}
	got := stepsOf(t, s, "w")
	if len(got) != 3 {
		t.Fatalf("want 3 rows, got %+v", got)
	}
	if got[1].Kind != "end" || got[1].Step != "All green." || got[1].At != 50 || got[1].Failed {
		t.Fatalf("turn end: %+v", got[1])
	}
	if !got[0].Failed || got[0].Step != "boom" {
		t.Fatalf("failed turn end: %+v", got[0])
	}
}

func TestStepsCappedPerAgent(t *testing.T) {
	s := testStore(t)
	a, b := stepAgent(t, s, "a"), stepAgent(t, s, "b")
	for i := range maxSteps + 25 {
		if err := s.SetActivity(a, Activity{TurnMsg: 1, Step: fmt.Sprintf("Bash: step %d", i), StepAt: int64(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetActivity(b, Activity{TurnMsg: 1, Step: "Read: b.go", StepAt: 1}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM steps WHERE agent='a'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != maxSteps {
		t.Fatalf("pruned on insert: want %d rows for a, have %d", maxSteps, n)
	}
	got := stepsOf(t, s, "a")
	if got[0].Step != fmt.Sprintf("Bash: step %d", maxSteps+24) || got[len(got)-1].Step != "Bash: step 25" {
		t.Fatalf("kept the wrong rows: newest %q oldest %q", got[0].Step, got[len(got)-1].Step)
	}
	if got := stepsOf(t, s, "b"); len(got) != 1 {
		t.Fatalf("another agent's history was pruned: %+v", got)
	}
	if got, _ := s.Steps("a", 5); len(got) != 5 {
		t.Fatalf("limit: want 5, got %d", len(got))
	}
}

func TestStepsBestEffort(t *testing.T) {
	s := testStore(t)
	// No such spawn: the report itself is a no-op and the history write fails
	// quietly; neither may turn into an error for the node.
	if err := s.SetActivity(999, Activity{TurnMsg: 1, Step: "Bash: x", StepAt: 1}); err != nil {
		t.Fatalf("a failed history write leaked out of SetActivity: %v", err)
	}
	id := stepAgent(t, s, "w")
	if _, err := s.db.Exec(`DROP TABLE steps`); err != nil {
		t.Fatal(err)
	}
	if err := s.SetActivity(id, Activity{TurnMsg: 1, Step: "Bash: x", StepAt: 1}); err != nil {
		t.Fatalf("activity must still report with the history table gone: %v", err)
	}
	sp, err := s.Spawns(10)
	if err != nil || sp[0].Step != "Bash: x" {
		t.Fatalf("live step not recorded: %+v %v", sp, err)
	}
}

func TestStepsGoWithUnregister(t *testing.T) {
	s := testStore(t)
	id := stepAgent(t, s, "w")
	if err := s.SetActivity(id, Activity{TurnMsg: 1, Step: "Bash: x", StepAt: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.Unregister("w"); err != nil {
		t.Fatal(err)
	}
	if got := stepsOf(t, s, "w"); len(got) != 0 {
		t.Fatalf("steps outlived the agent: %+v", got)
	}
}

// The same history over the hub: the node reports through the Client, the
// dashboard reads through /v1/steps (invariant 7).
func TestStepsOverHTTP(t *testing.T) {
	c, s := testHub(t)
	id := stepAgent(t, c, "w")
	for i, step := range []string{"Read: a.go", "Edit: a.go"} {
		if err := c.SetActivity(id, Activity{TurnMsg: 3, Step: step, StepAt: int64(10 + i)}); err != nil {
			t.Fatal(err)
		}
	}
	remote := stepsOf(t, c, "w")
	local := stepsOf(t, s, "w")
	if len(remote) != 2 || remote[0].Step != "Edit: a.go" || remote[0].TurnMsg != 3 {
		t.Fatalf("over HTTP: %+v", remote)
	}
	if fmt.Sprint(remote) != fmt.Sprint(local) {
		t.Fatalf("hub and file disagree:\n%+v\n%+v", remote, local)
	}
	if got, err := c.Steps("nobody", 0); err != nil || len(got) != 0 {
		t.Fatalf("unknown agent should be an empty list: %+v %v", got, err)
	}
	if _, err := c.Steps("", 0); err == nil {
		t.Fatal("missing agent should be an error")
	}
}

// A guest may not read an agent's steps: they can come from rooms it can't see.
func TestStepsRefusedToGuests(t *testing.T) {
	srv, s, nick := guestHub(t)
	id, err := s.Spawn(SpawnSpec{Agent: "helper", Node: "box", Repo: "/tmp", Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetActivity(id, Activity{TurnMsg: 1, Step: "Bash: secret", StepAt: 1}); err != nil {
		t.Fatal(err)
	}
	resp, err := nick.Get(srv.URL + "/v1/steps?agent=helper")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("guest read steps: status %d", resp.StatusCode)
	}
}
