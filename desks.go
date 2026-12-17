package main

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Desks: two people (or more) share one gary, each with an orchestrator agent
// and workers of their own. An agent's desk says whose it is; the desk guard
// keeps one desk's agents from handing work to another desk's; tasks give an
// orchestrator a board of what it handed out; locks keep agents from fighting
// over one phone, one DEV place or one Sober.

const desksSchema = `
CREATE TABLE IF NOT EXISTS tasks (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    desk        TEXT NOT NULL DEFAULT '',
    from_agent  TEXT NOT NULL,
    to_agent    TEXT NOT NULL,
    body        TEXT NOT NULL,
    status      TEXT NOT NULL DEFAULT 'open',
    result      TEXT NOT NULL DEFAULT '',
    message_id  INTEGER NOT NULL DEFAULT 0,
    created_at  INTEGER NOT NULL,
    updated_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_tasks ON tasks(desk, status, id);
CREATE TABLE IF NOT EXISTS locks (
    name        TEXT PRIMARY KEY,
    holder      TEXT NOT NULL,
    note        TEXT NOT NULL DEFAULT '',
    acquired_at INTEGER NOT NULL,
    expires_at  INTEGER NOT NULL
);`

// sharedDesk is the desk anyone may use, like an agent with no desk at all.
const sharedDesk = "shared"

func ownedDesk(desk string) bool { return desk != "" && desk != sharedDesk }

// deskBlocks is the desk guard's whole rule: an agent on one owned desk may not
// hand work to an agent on a different owned desk. Shared and unowned agents
// send to and receive from anyone.
func deskBlocks(fromDesk, toDesk string) bool {
	return ownedDesk(fromDesk) && ownedDesk(toDesk) && fromDesk != toDesk
}

// checkDesks validates a direct send: both ends registered (invariant 3) and the
// desk guard. People (dashboard accounts) are never blocked. Channel posts do not
// come through here: a room is a place both desks chose to share.
func checkDesks(tx *sql.Tx, from, to string, isPerson func(string) bool) error {
	fromDesk, err := deskOf(tx, from)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: sender %q", ErrUnregistered, from)
	} else if err != nil {
		return err
	}
	toDesk, err := deskOf(tx, to)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: recipient %q", ErrUnregistered, to)
	} else if err != nil {
		return err
	}
	if deskBlocks(fromDesk, toDesk) && !(isPerson != nil && isPerson(from)) {
		return fmt.Errorf("%w: desk guard: %s is on the %s desk and %s is on the %s desk; "+
			"ask the %s desk's orchestrator, or use a shared agent", ErrGuard, to, toDesk, from, fromDesk, toDesk)
	}
	return nil
}

func deskOf(tx *sql.Tx, agent string) (string, error) {
	var d string
	err := tx.QueryRow(`SELECT desk FROM agents WHERE name=?`, agent).Scan(&d)
	return d, err
}

// --- tasks ---

type Task struct {
	ID        int64  `json:"id"`
	Desk      string `json:"desk"`
	From      string `json:"from"`
	To        string `json:"to"`
	Body      string `json:"body"`
	Status    string `json:"status"` // open|doing|waiting|done|cancelled
	Result    string `json:"result,omitempty"`
	MessageID int64  `json:"message_id"` // the message that told the assignee
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
	// While waiting: what for, and since when (unix seconds). Both clear when the status moves on.
	WaitingOn    string `json:"waiting_on,omitempty"`
	WaitingSince int64  `json:"waiting_since,omitempty"`
}

type TaskSpec struct {
	From string `json:"from"`
	To   string `json:"to"`
	Desk string `json:"desk,omitempty"` // default: the assignee's desk, else the sender's
	Body string `json:"body"`
}

type TaskFilter struct {
	Desk string `json:"desk,omitempty"`
	To   string `json:"to,omitempty"`
	Open bool   `json:"open,omitempty"` // open, doing or waiting only
}

// waiting (task #202) is open work held up by something outside it (a review, a phone, a person), so the board
// doesn't show it as being worked on. It needs a reason (--on), which clears when the status moves on.
var taskStatuses = map[string]bool{"open": true, "doing": true, "waiting": true, "done": true, "cancelled": true}

const taskCols = `id, desk, from_agent, to_agent, body, status, result, message_id, created_at, updated_at, waiting_on, waiting_since`

func scanTask(sc scanner, t *Task) error {
	return sc.Scan(&t.ID, &t.Desk, &t.From, &t.To, &t.Body, &t.Status, &t.Result, &t.MessageID, &t.CreatedAt, &t.UpdatedAt,
		&t.WaitingOn, &t.WaitingSince)
}

// NewTask records a task and tells its assignee with an ordinary message, in one
// transaction. The message goes through the same checks as a send (the guard,
// the desk guard) and expects no reply: the answer is the task's status, which
// `gary task status` sets and which reaches the creator when the task closes.
func (s *Store) NewTask(spec TaskSpec) (Task, error) {
	if err := checkGuard(spec.Body); err != nil {
		return Task{}, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Task{}, err
	}
	defer tx.Rollback()
	if err := checkDesks(tx, spec.From, spec.To, s.isPerson); err != nil {
		return Task{}, err
	}
	desk := strings.TrimSpace(spec.Desk)
	if desk == "" {
		if desk, err = deskOf(tx, spec.To); err != nil {
			return Task{}, err
		}
	}
	if desk == "" {
		if desk, err = deskOf(tx, spec.From); err != nil {
			return Task{}, err
		}
	}
	now := time.Now().Unix()
	res, err := tx.Exec(`INSERT INTO tasks(desk, from_agent, to_agent, body, created_at, updated_at) VALUES(?,?,?,?,?,?)`,
		desk, spec.From, spec.To, spec.Body, now, now)
	if err != nil {
		return Task{}, fmt.Errorf("new task: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Task{}, err
	}
	body := fmt.Sprintf("Task #%d from %s:\n\n%s\n\n---\nMark it as you go: `gary task status %d doing --from %s`, then "+
		"`gary task status %d done --result \"<what you did>\" --from %s` (or cancelled, with the reason).",
		id, spec.From, spec.Body, id, spec.To, id, spec.To)
	msgID, err := insertMessage(tx, Outgoing{From: spec.From, To: spec.To, Body: body})
	if err != nil {
		return Task{}, err
	}
	if _, err := tx.Exec(`UPDATE tasks SET message_id=? WHERE id=?`, msgID, id); err != nil {
		return Task{}, fmt.Errorf("new task: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Task{}, err
	}
	return Task{ID: id, Desk: desk, From: spec.From, To: spec.To, Body: spec.Body, Status: "open",
		MessageID: msgID, CreatedAt: now, UpdatedAt: now}, nil
}

// SetTaskStatus moves a task along. Its creator and assignee may, and so may
// anyone the desk guard would let send to that desk. When someone other than the
// creator closes it (done or cancelled), the creator gets the result as a
// message that expects no reply, so an orchestrator learns its work came back
// without polling the board. waiting needs `on` (what it waits for); every other status takes none and clears it.
// Who may set waiting is the same rule as doing.
func (s *Store) SetTaskStatus(id int64, status, result, from, on string) (Task, error) {
	if !taskStatuses[status] {
		return Task{}, fmt.Errorf("unknown task status %q (want open, doing, waiting, done or cancelled)", status)
	}
	on = strings.TrimSpace(on)
	if status == "waiting" && on == "" {
		return Task{}, errors.New("waiting needs --on \"<what for>\"")
	}
	if status != "waiting" && on != "" {
		return Task{}, fmt.Errorf("--on is only for waiting (not %s)", status)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Task{}, err
	}
	defer tx.Rollback()
	t, err := getTask(tx, id)
	if err != nil {
		return Task{}, err
	}
	fromDesk, err := deskOf(tx, from)
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, fmt.Errorf("%w: %q", ErrUnregistered, from)
	} else if err != nil {
		return Task{}, err
	}
	if from != t.From && from != t.To && deskBlocks(fromDesk, t.Desk) && !(s.isPerson != nil && s.isPerson(from)) {
		return Task{}, fmt.Errorf("%w: desk guard: task #%d is on the %s desk and %s is on the %s desk", ErrGuard, id, t.Desk, from, fromDesk)
	}
	now := time.Now().Unix()
	if result != "" {
		t.Result = result
	}
	since := int64(0)
	if status == "waiting" {
		since = now
		if t.Status == "waiting" && t.WaitingSince > 0 {
			since = t.WaitingSince // still waiting (a new reason or result): the clock keeps running
		}
	}
	if _, err := tx.Exec(`UPDATE tasks SET status=?, result=?, updated_at=?, waiting_on=?, waiting_since=? WHERE id=?`,
		status, t.Result, now, on, since, id); err != nil {
		return Task{}, fmt.Errorf("task #%d: %w", id, err)
	}
	t.WaitingOn, t.WaitingSince = on, since
	closing := (status == "done" || status == "cancelled") && t.Status != status
	t.Status, t.UpdatedAt = status, now
	if closing && from != t.From {
		if _, err := deskOf(tx, t.From); err == nil { // creator still registered
			note := fmt.Sprintf("Task #%d is %s (by %s): %s", id, status, from, firstLine(t.Body))
			if t.Result != "" {
				note += "\n\nResult:\n" + t.Result
			}
			if _, err := insertMessage(tx, Outgoing{From: from, To: t.From, Body: note}); err != nil {
				return Task{}, err
			}
		}
	}
	return t, tx.Commit()
}

func (s *Store) GetTask(id int64) (Task, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return Task{}, err
	}
	defer tx.Rollback()
	return getTask(tx, id)
}

func getTask(tx *sql.Tx, id int64) (Task, error) {
	var t Task
	err := scanTask(tx.QueryRow(`SELECT `+taskCols+` FROM tasks WHERE id=?`, id), &t)
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, fmt.Errorf("%w: task #%d", ErrNotFound, id)
	}
	if err != nil {
		return Task{}, fmt.Errorf("task #%d: %w", id, err)
	}
	return t, nil
}

// Tasks lists tasks, newest first, capped at 500.
func (s *Store) Tasks(f TaskFilter) ([]Task, error) {
	q := `SELECT ` + taskCols + ` FROM tasks WHERE 1=1`
	var args []any
	if f.Desk != "" {
		q += ` AND desk=?`
		args = append(args, f.Desk)
	}
	if f.To != "" {
		q += ` AND to_agent=?`
		args = append(args, f.To)
	}
	if f.Open {
		q += ` AND status IN ('open','doing','waiting')`
	}
	rows, err := s.db.Query(q+` ORDER BY id DESC LIMIT 500`, args...)
	if err != nil {
		return nil, fmt.Errorf("tasks: %w", err)
	}
	defer rows.Close()
	var out []Task
	for rows.Next() {
		var t Task
		if err := scanTask(rows, &t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return clip(s, 120)
}

// --- locks ---

// Lock is a named claim on a shared resource ("phone-slow", "dev-place",
// "sober"). It is advisory: gary does not stop anyone using the thing, it stops
// two agents both believing they hold it. Every lock expires, so a holder that
// dies frees it on its own.
type Lock struct {
	Name       string `json:"name"`
	Holder     string `json:"holder"`
	Note       string `json:"note,omitempty"`
	AcquiredAt int64  `json:"acquired_at"`
	ExpiresAt  int64  `json:"expires_at"`
}

const defaultLockTTL = 2 * time.Hour

// AcquireLock takes name for by, or renews it if by already holds it. It fails
// with ErrConflict while anyone else holds an unexpired lock on it.
func (s *Store) AcquireLock(name, by string, ttl time.Duration, note string) (Lock, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return Lock{}, fmt.Errorf("lock name required")
	}
	if ttl <= 0 {
		ttl = defaultLockTTL
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Lock{}, err
	}
	defer tx.Rollback()
	if _, err := deskOf(tx, by); errors.Is(err, sql.ErrNoRows) {
		return Lock{}, fmt.Errorf("%w: %q", ErrUnregistered, by)
	} else if err != nil {
		return Lock{}, err
	}
	now := time.Now().Unix()
	var cur Lock
	err = tx.QueryRow(`SELECT name, holder, note, acquired_at, expires_at FROM locks WHERE name=?`, name).
		Scan(&cur.Name, &cur.Holder, &cur.Note, &cur.AcquiredAt, &cur.ExpiresAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return Lock{}, fmt.Errorf("lock %q: %w", name, err)
	case cur.Holder != by && cur.ExpiresAt > now:
		msg := fmt.Sprintf("%s is held by %s until %s", name, cur.Holder, time.Unix(cur.ExpiresAt, 0).Format(time.RFC3339))
		if cur.Note != "" {
			msg += " (" + cur.Note + ")"
		}
		return Lock{}, fmt.Errorf("%w: %s", ErrConflict, msg)
	}
	l := Lock{Name: name, Holder: by, Note: note, AcquiredAt: now, ExpiresAt: now + int64(ttl/time.Second)}
	if cur.Holder == by && cur.ExpiresAt > now {
		l.AcquiredAt = cur.AcquiredAt // a renewal, not a new hold
	}
	if _, err := tx.Exec(`
		INSERT INTO locks(name, holder, note, acquired_at, expires_at) VALUES(?,?,?,?,?)
		ON CONFLICT(name) DO UPDATE SET holder=excluded.holder, note=excluded.note,
			acquired_at=excluded.acquired_at, expires_at=excluded.expires_at`,
		l.Name, l.Holder, l.Note, l.AcquiredAt, l.ExpiresAt); err != nil {
		return Lock{}, fmt.Errorf("lock %q: %w", name, err)
	}
	return l, tx.Commit()
}

// ReleaseLock frees name. Only its holder may, unless force (the operator
// clearing a lock whose holder is gone).
func (s *Store) ReleaseLock(name, by string, force bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var holder string
	var expires int64
	err = tx.QueryRow(`SELECT holder, expires_at FROM locks WHERE name=?`, name).Scan(&holder, &expires)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && expires <= time.Now().Unix() && !force && holder != by) {
		return fmt.Errorf("%w: nobody holds %s", ErrNotFound, name)
	}
	if err != nil {
		return fmt.Errorf("unlock %q: %w", name, err)
	}
	if holder != by && !force {
		return fmt.Errorf("%w: %s is held by %s, not %s (an operator can pass --force)", ErrConflict, name, holder, by)
	}
	if _, err := tx.Exec(`DELETE FROM locks WHERE name=?`, name); err != nil {
		return fmt.Errorf("unlock %q: %w", name, err)
	}
	return tx.Commit()
}

// Locks lists the locks currently held. An expired lock is free and not listed.
func (s *Store) Locks() ([]Lock, error) {
	rows, err := s.db.Query(`SELECT name, holder, note, acquired_at, expires_at FROM locks
		WHERE expires_at > ? ORDER BY name`, time.Now().Unix())
	if err != nil {
		return nil, fmt.Errorf("locks: %w", err)
	}
	defer rows.Close()
	var out []Lock
	for rows.Next() {
		var l Lock
		if err := rows.Scan(&l.Name, &l.Holder, &l.Note, &l.AcquiredAt, &l.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// registerDesks is the HTTP face of tasks and locks: the same Store calls, so a
// hub and a local file answer alike (invariant 7).
func registerDesks(mux *http.ServeMux, s *Store) {
	handle(mux, "/v1/tasks", func(r *http.Request) (any, error) {
		q := r.URL.Query()
		return nonNil(s.Tasks(TaskFilter{Desk: q.Get("desk"), To: q.Get("to"), Open: q.Get("open") != ""}))
	})
	handle(mux, "/v1/tasks/get", func(r *http.Request) (any, error) {
		return s.GetTask(int64(intParam(r, "id", 0)))
	})
	handle(mux, "/v1/tasks/new", func(r *http.Request) (any, error) {
		var in TaskSpec
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return s.NewTask(in)
	})
	handle(mux, "/v1/tasks/status", func(r *http.Request) (any, error) {
		var in struct {
			ID     int64  `json:"id"`
			Status string `json:"status"`
			Result string `json:"result"`
			From   string `json:"from"`
			On     string `json:"on"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return s.SetTaskStatus(in.ID, in.Status, in.Result, in.From, in.On)
	})
	handle(mux, "/v1/locks", func(r *http.Request) (any, error) {
		return nonNil(s.Locks())
	})
	handle(mux, "/v1/locks/acquire", func(r *http.Request) (any, error) {
		var in struct {
			Name    string `json:"name"`
			By      string `json:"by"`
			TTLSecs int64  `json:"ttl_secs"`
			Note    string `json:"note"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return s.AcquireLock(in.Name, in.By, time.Duration(in.TTLSecs)*time.Second, in.Note)
	})
	handle(mux, "/v1/locks/release", func(r *http.Request) (any, error) {
		var in struct {
			Name  string `json:"name"`
			By    string `json:"by"`
			Force bool   `json:"force"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return ok{}, s.ReleaseLock(in.Name, in.By, in.Force)
	})
}
