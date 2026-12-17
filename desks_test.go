package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func regDesk(t *testing.T, b Backend, name, desk, role string) {
	t.Helper()
	if err := b.RegisterAgent(AgentSpec{Name: name, Desk: desk, Role: role}); err != nil {
		t.Fatal(err)
	}
}

func agentNamed(t *testing.T, b Backend, name string) Agent {
	t.Helper()
	agents, err := b.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range agents {
		if a.Name == name {
			return a
		}
	}
	t.Fatalf("agent %q not listed", name)
	return Agent{}
}

func TestRegisterKeepsDeskAndRole(t *testing.T) {
	s := testStore(t)
	regDesk(t, s, "coder", "nick", "worker")
	// A plain re-register (and a node re-registering the agent it runs) must not
	// strip the owner, the same as node (invariant 5).
	if err := s.Register("coder", "new description"); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterOn("coder", "on a node", "n1"); err != nil {
		t.Fatal(err)
	}
	if a := agentNamed(t, s, "coder"); a.Desk != "nick" || a.Role != "worker" || a.Node != "n1" {
		t.Fatalf("re-register cleared desk/role: %+v", a)
	}
	regDesk(t, s, "coder", "shared", "tester")
	if a := agentNamed(t, s, "coder"); a.Desk != "shared" || a.Role != "tester" {
		t.Fatalf("explicit desk/role should replace: %+v", a)
	}
	if err := s.RegisterAgent(AgentSpec{Name: "x", Role: "boss"}); err == nil {
		t.Fatal("an unknown role must be rejected")
	}
}

func TestListShowsQueueDepth(t *testing.T) {
	s := testStore(t)
	mustReg(t, s, "a")
	mustReg(t, s, "b")
	for i := 0; i < 3; i++ {
		if _, err := s.Send("a", "b", fmt.Sprintf("job %d", i), false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Recv("b"); err != nil {
		t.Fatal(err)
	}
	if a := agentNamed(t, s, "b"); a.Pending != 2 {
		t.Fatalf("pending = %d, want 2", a.Pending)
	}
	if a := agentNamed(t, s, "a"); a.Pending != 0 {
		t.Fatalf("pending = %d, want 0", a.Pending)
	}
}

// deskGuardCases runs against any Backend, so local and hub are held to the
// same rule (invariant 7).
func deskGuardCases(t *testing.T, b Backend) {
	t.Helper()
	regDesk(t, b, "j-orch", "jesse", "orchestrator")
	regDesk(t, b, "j-worker", "jesse", "worker")
	regDesk(t, b, "n-orch", "nick", "orchestrator")
	regDesk(t, b, "pool", "shared", "worker")
	regDesk(t, b, "loose", "", "")
	regDesk(t, b, "admin", "", "") // a person on the dashboard

	_, err := b.Send("j-orch", "n-orch", "please build the shop", false)
	if !errors.Is(err, ErrGuard) || !strings.Contains(err.Error(), `nick`) {
		t.Fatalf("cross-desk send: got %v, want a desk guard error naming nick's desk", err)
	}
	for _, c := range [][2]string{
		{"j-orch", "j-worker"}, // same desk
		{"j-orch", "pool"},     // shared recipient
		{"pool", "n-orch"},     // shared sender
		{"loose", "n-orch"},    // unowned sender
		{"j-orch", "loose"},    // unowned recipient
		{"admin", "n-orch"},    // a person
	} {
		if _, err := b.Send(c[0], c[1], "real work for you", false); err != nil {
			t.Errorf("%s -> %s should pass the desk guard: %v", c[0], c[1], err)
		}
	}
	if err := b.CreateChannel("studio", ""); err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"j-orch", "n-orch"} {
		if err := b.JoinChannel("studio", a); err != nil {
			t.Fatal(err)
		}
	}
	if ids, err := b.Post("j-orch", "studio", "DEV place is free"); err != nil || len(ids) != 1 {
		t.Fatalf("a channel post is never desk-guarded: %v %v", ids, err)
	}
}

func TestDeskGuard(t *testing.T) {
	s := testStore(t)
	s.isPerson = func(n string) bool { return n == "admin" }
	deskGuardCases(t, s)
	// A person given a desk by mistake is still never blocked.
	regDesk(t, s, "admin", "jesse", "")
	if _, err := s.Send("admin", "n-orch", "a person may ask anyone", false); err != nil {
		t.Fatalf("a person must never be desk-guarded: %v", err)
	}
}

func TestClientDeskGuard(t *testing.T) {
	s := testStore(t)
	users := &userStore{users: map[string]credential{"admin": {}}}
	srv := httptest.NewServer(hubHandler(s, serveOpts{token: testToken, api: true, users: users}))
	t.Cleanup(srv.Close)
	deskGuardCases(t, NewClient(srv.URL, testToken))
}

func TestUrgentJumpsTheQueueFIFOWithin(t *testing.T) {
	s := testStore(t)
	mustReg(t, s, "a")
	mustReg(t, s, "b")
	for _, m := range []struct {
		body   string
		urgent bool
	}{{"n1", false}, {"u1", true}, {"n2", false}, {"u2", true}} {
		if _, err := s.SendMsg(Outgoing{From: "a", To: "b", Body: m.body, Urgent: m.urgent}); err != nil {
			t.Fatal(err)
		}
	}
	inbox, _ := s.Inbox("b")
	var peek []string
	for _, m := range inbox {
		peek = append(peek, m.Body)
	}
	if got := strings.Join(peek, ","); got != "u1,u2,n1,n2" {
		t.Fatalf("inbox order = %s, want what recv will hand out", got)
	}
	for _, want := range []string{"u1", "u2", "n1", "n2"} {
		m, err := s.Recv("b")
		if err != nil || m == nil || m.Body != want {
			t.Fatalf("recv: got %+v %v, want %s", m, err, want)
		}
		if m.Urgent != (want[0] == 'u') {
			t.Fatalf("urgent flag lost: %+v", m)
		}
	}
}

func retractCases(t *testing.T, b Backend) {
	t.Helper()
	for _, n := range []string{"a", "b", "c"} {
		regDesk(t, b, n, "", "")
	}
	id, err := b.Send("a", "b", "deploy v1", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Retract(id, "c"); !errors.Is(err, ErrConflict) {
		t.Fatalf("retracting someone else's message: got %v, want ErrConflict", err)
	}
	if err := b.Retract(id, "a"); err != nil {
		t.Fatal(err)
	}
	if err := b.Retract(id, "a"); !errors.Is(err, ErrConflict) {
		t.Fatalf("retracting twice: got %v, want ErrConflict", err)
	}
	if err := b.Retract(999, "a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("retracting nothing: got %v, want ErrNotFound", err)
	}
	if m, _ := b.Recv("b"); m != nil {
		t.Fatalf("a retracted message must never be delivered: %+v", m)
	}

	old, _ := b.Send("a", "b", "deploy v2", false)
	newID, err := b.SendMsg(Outgoing{From: "a", To: "b", Body: "deploy v3", Replaces: old})
	if err != nil {
		t.Fatal(err)
	}
	// Replacing something not yours (or no longer pending) enqueues nothing.
	if _, err := b.SendMsg(Outgoing{From: "c", To: "b", Body: "deploy v4", Replaces: newID}); !errors.Is(err, ErrConflict) {
		t.Fatalf("replacing someone else's message: got %v, want ErrConflict", err)
	}
	inbox, _ := b.Inbox("b")
	if len(inbox) != 1 || inbox[0].ID != newID || inbox[0].Body != "deploy v3" {
		t.Fatalf("after a replace exactly the new message waits: %+v", inbox)
	}
	m, _ := b.Recv("b")
	if err := b.Retract(m.ID, "a"); !errors.Is(err, ErrConflict) {
		t.Fatalf("retracting a read message: got %v, want ErrConflict", err)
	}
}

func TestRetractAndReplace(t *testing.T) { retractCases(t, testStore(t)) }

func TestClientRetractAndReplace(t *testing.T) {
	c, _ := testHub(t)
	retractCases(t, c)
}

func TestRecvBatchFoldsOneSendersRun(t *testing.T) {
	s := testStore(t)
	for _, n := range []string{"boss", "other", "coder"} {
		mustReg(t, s, n)
	}
	send := func(from, body string, reply bool) int64 {
		id, err := s.Send(from, "coder", body, reply)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	send("boss", "do X", false)
	send("boss", "also Y", false)
	send("boss", "actually Z", false)
	send("other", "unrelated", false)
	send("boss", "after other", false)
	send("boss", "answer me", true)
	send("boss", "trailing", false)

	bodies := func(ms []Message) string {
		var out []string
		for _, m := range ms {
			out = append(out, m.Body)
		}
		return strings.Join(out, "|")
	}
	for _, want := range []string{
		"do X|also Y|actually Z", // one sender's run
		"unrelated",              // stops at another sender
		"after other",            // stops before a message that expects a reply
		"answer me",              // a message expecting a reply stands alone
		"trailing",
	} {
		ms, err := s.RecvBatch("coder", maxBatch)
		if err != nil {
			t.Fatal(err)
		}
		if got := bodies(ms); got != want {
			t.Fatalf("batch = %q, want %q", got, want)
		}
		for _, m := range ms {
			if m.Status != "acked" {
				t.Fatalf("every message in a batch is acked with it: %+v", m)
			}
		}
	}
	if inbox, _ := s.Inbox("coder"); len(inbox) != 0 {
		t.Fatalf("all mail should be consumed: %+v", inbox)
	}

	for i := 0; i < maxBatch+3; i++ {
		send("boss", fmt.Sprintf("step %d", i), false)
	}
	if ms, _ := s.RecvBatch("coder", 100); len(ms) != maxBatch {
		t.Fatalf("batch of %d, want the cap %d", len(ms), maxBatch)
	}
	if ms, _ := s.RecvBatch("coder", 1); len(ms) != 1 {
		t.Fatalf("max 1 must be a plain recv, got %d", len(ms))
	}
}

func TestClientRecvBatch(t *testing.T) {
	c, _ := testHub(t)
	for _, n := range []string{"boss", "coder"} {
		regDesk(t, c, n, "", "")
	}
	for _, b := range []string{"one", "two"} {
		if _, err := c.Send("boss", "coder", b, false); err != nil {
			t.Fatal(err)
		}
	}
	ms, err := c.RecvBatchWait(context.Background(), "coder", 0, maxBatch)
	if err != nil || len(ms) != 2 || ms[1].Body != "two" {
		t.Fatalf("batch over HTTP: %+v %v", ms, err)
	}
	if ms, err := c.RecvBatchWait(context.Background(), "coder", 0, maxBatch); err != nil || len(ms) != 0 {
		t.Fatalf("empty batch over HTTP: %+v %v", ms, err)
	}
}

// A node newer than its hub asks for a batch; the old hub answers with one
// message object, which must still arrive as a batch of one.
func TestClientRecvBatchFromAnOldHub(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":7,"from":"boss","to":"coder","body":"hi","status":"acked","created_at":1}`))
	}))
	t.Cleanup(srv.Close)
	ms, err := NewClient(srv.URL, "").RecvBatchWait(context.Background(), "coder", 0, maxBatch)
	if err != nil || len(ms) != 1 || ms[0].ID != 7 {
		t.Fatalf("old hub reply: %+v %v", ms, err)
	}
}

func TestInboundBatchListsEachMessageInOrder(t *testing.T) {
	one := Message{ID: 1, From: "boss", Body: "solo"}
	if inboundBatch([]Message{one}) != inbound(&one) {
		t.Fatal("a batch of one must read exactly like a single message")
	}
	got := inboundBatch([]Message{
		{ID: 4, From: "boss", Body: "do X", CreatedAt: 1797000000},
		{ID: 6, From: "boss", Body: "also Y", CreatedAt: 1797000060},
	})
	x, y := strings.Index(got, "#4"), strings.Index(got, "#6")
	if x < 0 || y < x || !strings.Contains(got, "do X") || !strings.Contains(got, "2026-") {
		t.Fatalf("batch prompt must list each id and time in order:\n%s", got)
	}
	if !strings.Contains(got, "No reply is expected") {
		t.Fatalf("a batch never expects a reply, and must say so:\n%s", got)
	}
}

func TestNodeFoldsQueuedRunIntoOneTurn(t *testing.T) {
	s := testStore(t)
	bin, record := stubClaude(t, "done")
	mustReg(t, s, "planner")
	mustReg(t, s, "coder")
	for _, b := range []string{"do X", "also Y", "actually Z"} {
		if _, err := s.Send("planner", "coder", b, false); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go runNode(ctx, s, "n1", bin, time.Minute)
	eventually(t, "node heartbeat", func() bool { n, _ := s.Nodes(); return len(n) == 1 })
	if _, err := s.Spawn(SpawnSpec{Agent: "coder", Node: "n1", Repo: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "turn finished", func() bool {
		sp, _ := s.Spawns(1)
		return len(sp) == 1 && sp[0].LastTurnAt != 0
	})
	b, _ := os.ReadFile(record)
	if n := strings.Count(string(b), "CWD="); n != 1 {
		t.Fatalf("three queued messages from one sender should be one turn, got %d", n)
	}
	if !strings.Contains(string(b), "3 messages") || !strings.Contains(string(b), "actually Z") {
		t.Fatalf("the turn should see all three:\n%s", b)
	}
	if inbox, _ := s.Inbox("coder"); len(inbox) != 0 {
		t.Fatalf("folded messages must be acked: %+v", inbox)
	}
	if inbox, _ := s.Inbox("planner"); len(inbox) != 0 {
		t.Fatalf("no reply was asked, none may be sent: %+v", inbox)
	}
}

func taskCases(t *testing.T, b Backend) {
	t.Helper()
	regDesk(t, b, "j-orch", "jesse", "orchestrator")
	regDesk(t, b, "j-art", "jesse", "art")
	regDesk(t, b, "n-orch", "nick", "orchestrator")

	if _, err := b.NewTask(TaskSpec{From: "n-orch", To: "j-art", Body: "draw a logo"}); !errors.Is(err, ErrGuard) {
		t.Fatalf("a task across desks: got %v, want the desk guard", err)
	}
	task, err := b.NewTask(TaskSpec{From: "j-orch", To: "j-art", Body: "draw a logo\nblue, round"})
	if err != nil {
		t.Fatal(err)
	}
	if task.Desk != "jesse" || task.Status != "open" || task.MessageID == 0 {
		t.Fatalf("new task: %+v", task)
	}
	inbox, _ := b.Inbox("j-art")
	if len(inbox) != 1 || inbox[0].ID != task.MessageID || !strings.Contains(inbox[0].Body, fmt.Sprintf("Task #%d", task.ID)) ||
		inbox[0].ExpectsReply {
		t.Fatalf("the assignee gets an ordinary message naming the task: %+v", inbox)
	}
	b.Recv("j-art")

	if _, err := b.SetTaskStatus(task.ID, "finished", "", "j-art", ""); err == nil {
		t.Fatal("an unknown status must be rejected")
	}
	if _, err := b.SetTaskStatus(task.ID, "done", "", "n-orch", ""); !errors.Is(err, ErrGuard) {
		t.Fatalf("another desk closing the task: got %v, want the desk guard", err)
	}
	if _, err := b.SetTaskStatus(task.ID, "doing", "", "j-art", ""); err != nil {
		t.Fatal(err)
	}
	if inbox, _ := b.Inbox("j-orch"); len(inbox) != 0 {
		t.Fatalf("progress is on the board, not in the creator's inbox: %+v", inbox)
	}
	done, err := b.SetTaskStatus(task.ID, "done", "logo.png in assets/", "j-art", "")
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != "done" || done.Result != "logo.png in assets/" {
		t.Fatalf("task after done: %+v", done)
	}
	inbox, _ = b.Inbox("j-orch")
	if len(inbox) != 1 || !strings.Contains(inbox[0].Body, "logo.png") || inbox[0].ExpectsReply {
		t.Fatalf("closing a task tells its creator, expecting nothing back: %+v", inbox)
	}

	got, err := b.GetTask(task.ID)
	if err != nil || got.Status != "done" || got.Body != "draw a logo\nblue, round" {
		t.Fatalf("show: %+v %v", got, err)
	}
	if _, err := b.GetTask(999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing task: got %v, want ErrNotFound", err)
	}
	if _, err := b.NewTask(TaskSpec{From: "n-orch", To: "n-orch", Body: "ship the shop"}); err != nil {
		t.Fatal(err)
	}
	all, _ := b.Tasks(TaskFilter{})
	jesse, _ := b.Tasks(TaskFilter{Desk: "jesse"})
	open, _ := b.Tasks(TaskFilter{Open: true})
	toArt, _ := b.Tasks(TaskFilter{To: "j-art"})
	if len(all) != 2 || len(jesse) != 1 || len(open) != 1 || open[0].Desk != "nick" || len(toArt) != 1 {
		t.Fatalf("filters: all=%d jesse=%d open=%+v to=%d", len(all), len(jesse), open, len(toArt))
	}
}

func TestTasks(t *testing.T) { taskCases(t, testStore(t)) }

func TestClientTasks(t *testing.T) {
	c, _ := testHub(t)
	taskCases(t, c)
}

func lockCases(t *testing.T, b Backend) {
	t.Helper()
	regDesk(t, b, "tester", "jesse", "tester")
	regDesk(t, b, "other", "nick", "tester")

	l, err := b.AcquireLock("phone-slow", "tester", time.Hour, "first session run")
	if err != nil || l.Holder != "tester" || l.ExpiresAt-l.AcquiredAt != 3600 {
		t.Fatalf("lock: %+v %v", l, err)
	}
	_, err = b.AcquireLock("phone-slow", "other", 0, "")
	if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "tester") {
		t.Fatalf("taking a held lock: got %v, want ErrConflict naming the holder", err)
	}
	if _, err := b.AcquireLock("phone-slow", "tester", 2*time.Hour, "still going"); err != nil {
		t.Fatalf("the holder renews its own lock: %v", err)
	}
	if _, err := b.AcquireLock("phone-slow", "ghost", 0, ""); !errors.Is(err, ErrUnregistered) {
		t.Fatalf("an unregistered holder: got %v", err)
	}
	locks, err := b.Locks()
	if err != nil || len(locks) != 1 || locks[0].Note != "still going" {
		t.Fatalf("locks: %+v %v", locks, err)
	}
	if err := b.ReleaseLock("phone-slow", "other", false); !errors.Is(err, ErrConflict) {
		t.Fatalf("unlocking someone else's lock: got %v, want ErrConflict", err)
	}
	if err := b.ReleaseLock("phone-slow", "tester", false); err != nil {
		t.Fatal(err)
	}
	if err := b.ReleaseLock("phone-slow", "tester", false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unlocking a free lock: got %v, want ErrNotFound", err)
	}
	if _, err := b.AcquireLock("sober", "tester", 0, ""); err != nil {
		t.Fatal(err)
	}
	if err := b.ReleaseLock("sober", "other", true); err != nil {
		t.Fatalf("--force frees a lock whoever holds it: %v", err)
	}
}

func TestLocks(t *testing.T) { lockCases(t, testStore(t)) }

func TestClientLocks(t *testing.T) {
	c, _ := testHub(t)
	lockCases(t, c)
}

func TestExpiredLockIsFree(t *testing.T) {
	s := testStore(t)
	mustReg(t, s, "a")
	mustReg(t, s, "b")
	if _, err := s.AcquireLock("dev-place", "a", time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE locks SET expires_at=?`, time.Now().Unix()-1); err != nil {
		t.Fatal(err)
	}
	if locks, _ := s.Locks(); len(locks) != 0 {
		t.Fatalf("an expired lock is not held: %+v", locks)
	}
	if l, err := s.AcquireLock("dev-place", "b", 0, ""); err != nil || l.Holder != "b" ||
		l.ExpiresAt-l.AcquiredAt != int64(defaultLockTTL/time.Second) {
		t.Fatalf("an expired lock is free to take, with the default ttl: %+v %v", l, err)
	}
}

// The live database was written by the schema before desks: no desk, role or
// urgent columns and no tasks or locks tables. Opening it must add them without
// touching a row.
func TestMigratesPreDeskDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pre-desks.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	mustReg(t, s, "a")
	mustReg(t, s, "b")
	for _, body := range []string{"first", "second"} {
		if _, err := s.Send("a", "b", body, false); err != nil {
			t.Fatal(err)
		}
	}
	for _, stmt := range []string{
		`ALTER TABLE agents DROP COLUMN desk`,
		`ALTER TABLE agents DROP COLUMN role`,
		`ALTER TABLE messages DROP COLUMN urgent`,
		`DROP TABLE tasks`,
		`DROP TABLE locks`,
	} {
		if _, err := s.db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	s.Close()

	s, err = Open(path)
	if err != nil {
		t.Fatalf("opening a pre-desk db must migrate it: %v", err)
	}
	defer s.Close()
	if a := agentNamed(t, s, "b"); a.Desk != "" || a.Role != "" || a.Pending != 2 {
		t.Fatalf("existing agents gain empty desk and role: %+v", a)
	}
	inbox, _ := s.Inbox("b")
	if len(inbox) != 2 || inbox[0].Body != "first" || inbox[0].ID != 1 || inbox[0].Urgent {
		t.Fatalf("migration changed the queue: %+v", inbox)
	}
	if _, err := s.NewTask(TaskSpec{From: "a", To: "b", Body: "a task after migrating"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AcquireLock("x", "a", 0, ""); err != nil {
		t.Fatal(err)
	}
	if err := migrate(s.db); err != nil {
		t.Fatalf("migration must be idempotent: %v", err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(1) FROM pragma_table_info('messages') WHERE name='urgent'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("urgent column: %d %v", n, err)
	}
}
