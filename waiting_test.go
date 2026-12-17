package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// Task #202: waiting needs a reason, keeps its clock while it stays waiting, clears both when the status moves on,
// counts as open work, and follows the doing rule for who may set it.
func waitingCases(t *testing.T, b Backend) {
	t.Helper()
	regDesk(t, b, "j-orch", "jesse", "orchestrator")
	regDesk(t, b, "j-art", "jesse", "art")
	regDesk(t, b, "n-orch", "nick", "orchestrator")
	task, err := b.NewTask(TaskSpec{From: "j-orch", To: "j-art", Body: "ship the logo"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.SetTaskStatus(task.ID, "waiting", "", "j-art", ""); err == nil || !strings.Contains(err.Error(), "--on") {
		t.Fatalf("waiting without --on: got %v, want an error naming --on", err)
	}
	if _, err := b.SetTaskStatus(task.ID, "waiting", "", "j-art", "   "); err == nil {
		t.Fatal("a blank --on is no reason")
	}
	if _, err := b.SetTaskStatus(task.ID, "doing", "", "j-art", "a review"); err == nil {
		t.Fatal("--on with another status must be refused")
	}
	if _, err := b.SetTaskStatus(task.ID, "waiting", "", "n-orch", "x"); err == nil {
		t.Fatal("another desk may not set waiting, as it may not set doing")
	}
	w, err := b.SetTaskStatus(task.ID, "waiting", "", "j-art", "orch-jesse's review")
	if err != nil {
		t.Fatal(err)
	}
	if w.Status != "waiting" || w.WaitingOn != "orch-jesse's review" || w.WaitingSince == 0 {
		t.Fatalf("set waiting: %+v", w)
	}
	again, err := b.SetTaskStatus(task.ID, "waiting", "draft in assets/", "j-orch", "the phone")
	if err != nil {
		t.Fatal(err)
	}
	if again.WaitingOn != "the phone" || again.WaitingSince != w.WaitingSince || again.Result != "draft in assets/" {
		t.Fatalf("a new reason keeps the clock and takes the result: %+v (since %d)", again, w.WaitingSince)
	}
	open, err := b.Tasks(TaskFilter{Desk: "jesse", Open: true})
	if err != nil || len(open) != 1 || open[0].Status != "waiting" || open[0].WaitingOn != "the phone" {
		t.Fatalf("task list --open includes waiting, with its reason: %+v %v", open, err)
	}
	got, err := b.GetTask(task.ID)
	if err != nil || got.WaitingOn != "the phone" {
		t.Fatalf("show: %+v %v", got, err)
	}
	doing, err := b.SetTaskStatus(task.ID, "doing", "", "j-art", "")
	if err != nil {
		t.Fatal(err)
	}
	if doing.WaitingOn != "" || doing.WaitingSince != 0 {
		t.Fatalf("moving on clears the reason and the clock: %+v", doing)
	}
	if got, _ := b.GetTask(task.ID); got.WaitingOn != "" || got.WaitingSince != 0 || got.Status != "doing" {
		t.Fatalf("stored after doing: %+v", got)
	}
	b.SetTaskStatus(task.ID, "done", "", "j-art", "")
	if open, _ := b.Tasks(TaskFilter{Desk: "jesse", Open: true}); len(open) != 0 {
		t.Fatalf("a done task is not open: %+v", open)
	}
}

func TestTaskWaiting(t *testing.T) { waitingCases(t, testStore(t)) }

func TestClientTaskWaiting(t *testing.T) {
	c, _ := testHub(t)
	waitingCases(t, c)
}

// A database from before #202 (tasks without waiting_on/waiting_since) keeps every task and gains the columns.
func TestMigratesPreWaitingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pre-waiting.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	regDesk(t, s, "j-orch", "jesse", "orchestrator")
	regDesk(t, s, "j-art", "jesse", "art")
	var ids []int64
	for _, body := range []string{"one", "two", "three"} {
		task, err := s.NewTask(TaskSpec{From: "j-orch", To: "j-art", Body: body})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, task.ID)
	}
	s.SetTaskStatus(ids[1], "doing", "", "j-art", "")
	for _, stmt := range []string{`ALTER TABLE tasks DROP COLUMN waiting_on`, `ALTER TABLE tasks DROP COLUMN waiting_since`} {
		if _, err := s.db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatalf("opening a pre-waiting db must migrate it: %v", err)
	}
	defer s.Close()
	all, err := s.Tasks(TaskFilter{})
	if err != nil || len(all) != 3 {
		t.Fatalf("every task survives: %+v %v", all, err)
	}
	for _, task := range all {
		if task.WaitingOn != "" || task.WaitingSince != 0 {
			t.Fatalf("old tasks start with no reason: %+v", task)
		}
	}
	if got, _ := s.GetTask(ids[1]); got.Status != "doing" || got.Body != "two" {
		t.Fatalf("a task's status and body are kept: %+v", got)
	}
	if _, err := s.SetTaskStatus(ids[0], "waiting", "", "j-art", "a review"); err != nil {
		t.Fatal(err)
	}
	if err := migrate(s.db); err != nil {
		t.Fatalf("migration must be idempotent: %v", err)
	}
}
