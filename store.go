package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Store is the whole persistence layer: one SQLite file, plain functions.
// isPerson, when set, names the dashboard accounts (people, not agents), which
// the desk guard never blocks. The hub and the local CLI both set it from the
// same users file, so the guard reads the same either way (invariant 7).
type Store struct {
	db       *sql.DB
	isPerson func(name string) bool
}

type Agent struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Node        string `json:"node"`
	Desk        string `json:"desk,omitempty"` // whose agent it is: jesse, nick, shared; '' = unowned
	Role        string `json:"role,omitempty"` // orchestrator|worker|art|tester|ops
	Pending     int    `json:"pending"`        // queue depth: messages waiting in its inbox
	CreatedAt   int64  `json:"created_at"`
	LastSeen    int64  `json:"last_seen"`
}

// AgentSpec is a registration. Empty Node, Desk and Role keep what the agent
// already has (invariant 5); Description is replaced, as it always was.
type AgentSpec struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Node        string `json:"node,omitempty"`
	Desk        string `json:"desk,omitempty"`
	Role        string `json:"role,omitempty"`
}

type Node struct {
	Name      string `json:"name"`
	Version   string `json:"version"`
	CreatedAt int64  `json:"created_at"`
	LastSeen  int64  `json:"last_seen"`
}

type SpawnSpec struct {
	Agent          string `json:"agent"`
	Node           string `json:"node"`
	Repo           string `json:"repo"`
	Prompt         string `json:"prompt,omitempty"`
	Model          string `json:"model,omitempty"`
	PermissionMode string `json:"permission_mode,omitempty"`
	Runtime        string `json:"runtime,omitempty"` // claude (default) or codex
	ProfileUser    string `json:"profile_user,omitempty"`
	Force          bool   `json:"force,omitempty"`
}

type Spawn struct {
	ID             int64  `json:"id"`
	Agent          string `json:"agent"`
	Node           string `json:"node"`
	Repo           string `json:"repo"`
	Prompt         string `json:"prompt"`
	Model          string `json:"model"`
	PermissionMode string `json:"permission_mode"`
	Runtime        string `json:"runtime"`
	ProfileUser    string `json:"profile_user,omitempty"`
	Status         string `json:"status"`
	SessionID      string `json:"session_id,omitempty"`
	PID            int    `json:"pid,omitempty"`
	Error          string `json:"error,omitempty"`
	CreatedAt      int64  `json:"created_at"`
	UpdatedAt      int64  `json:"updated_at"`
	ResetPending   bool   `json:"reset_pending,omitempty"` // next turn starts a fresh claude session
	Activity
}

// Activity is what a spawned agent is doing right now, as reported by its node:
// the turn in progress and the step inside it (the tool call claude is running),
// plus how the last finished turn went. TurnMsg is 0 between turns. It exists so
// "running" stops meaning both "working" and "stuck on one command for an hour".
type Activity struct {
	TurnMsg      int64  `json:"turn_msg,omitempty"`
	TurnFrom     string `json:"turn_from,omitempty"`
	TurnStarted  int64  `json:"turn_started,omitempty"`
	Step         string `json:"step,omitempty"`
	StepAt       int64  `json:"step_at,omitempty"`
	LastTurnAt   int64  `json:"last_turn_at,omitempty"`
	LastTurnSecs int64  `json:"last_turn_secs,omitempty"`
	LastResult   string `json:"last_result,omitempty"`
	LastFailed   bool   `json:"last_failed,omitempty"`
}

type Channel struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	CreatedAt   int64    `json:"created_at"`
	Members     []string `json:"members"`
}

type Message struct {
	ID           int64  `json:"id"`
	From         string `json:"from"`
	To           string `json:"to"`
	Body         string `json:"body"`
	Channel      string `json:"channel,omitempty"`
	ExpectsReply bool   `json:"expects_reply,omitempty"`
	Urgent       bool   `json:"urgent,omitempty"`
	Status       string `json:"status"`
	CreatedAt    int64  `json:"created_at"`
	AckedAt      *int64 `json:"acked_at,omitempty"`
}

// Outgoing is a send with every option. Send is the common case of it.
type Outgoing struct {
	From         string `json:"from"`
	To           string `json:"to"`
	Body         string `json:"body"`
	ExpectsReply bool   `json:"expects_reply"`
	Urgent       bool   `json:"urgent,omitempty"`   // dequeued before normal mail
	Replaces     int64  `json:"replaces,omitempty"` // your pending message to retract in the same transaction
}

var (
	ErrGuard        = errors.New("message rejected by send guard")
	ErrUnregistered = errors.New("agent not registered")
	ErrUnauthorized = errors.New("unauthorized")
	ErrConflict     = errors.New("conflict")
)

const schema = `
CREATE TABLE IF NOT EXISTS agents (
    name        TEXT PRIMARY KEY,
    description TEXT NOT NULL DEFAULT '',
    created_at  INTEGER NOT NULL,
    last_seen   INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS messages (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    from_agent    TEXT NOT NULL,
    to_agent      TEXT NOT NULL REFERENCES agents(name) ON DELETE CASCADE,
    body          TEXT NOT NULL,
    channel       TEXT NOT NULL DEFAULT '',
    expects_reply INTEGER NOT NULL DEFAULT 0,
    urgent        INTEGER NOT NULL DEFAULT 0,
    status        TEXT NOT NULL DEFAULT 'pending',
    created_at    INTEGER NOT NULL,
    acked_at      INTEGER
);
CREATE INDEX IF NOT EXISTS idx_inbox ON messages(to_agent, status, id);
CREATE TABLE IF NOT EXISTS channels (
    name        TEXT PRIMARY KEY,
    description TEXT NOT NULL DEFAULT '',
    created_at  INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS channel_members (
    channel   TEXT NOT NULL REFERENCES channels(name) ON DELETE CASCADE,
    agent     TEXT NOT NULL REFERENCES agents(name) ON DELETE CASCADE,
    joined_at INTEGER NOT NULL,
    PRIMARY KEY (channel, agent)
);
CREATE TABLE IF NOT EXISTS nodes (
    name       TEXT PRIMARY KEY,
    version    TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    last_seen  INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS spawns (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    agent           TEXT NOT NULL,
    node            TEXT NOT NULL,
    repo            TEXT NOT NULL,
    prompt          TEXT NOT NULL DEFAULT '',
    model           TEXT NOT NULL DEFAULT '',
    permission_mode TEXT NOT NULL DEFAULT 'acceptEdits',
    status          TEXT NOT NULL DEFAULT 'queued',
    session_id      TEXT,
    pid             INTEGER,
    error           TEXT,
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL,
    turn_msg        INTEGER NOT NULL DEFAULT 0,
    turn_from       TEXT NOT NULL DEFAULT '',
    turn_started    INTEGER NOT NULL DEFAULT 0,
    step            TEXT NOT NULL DEFAULT '',
    step_at         INTEGER NOT NULL DEFAULT 0,
    last_turn_at    INTEGER NOT NULL DEFAULT 0,
    last_turn_secs  INTEGER NOT NULL DEFAULT 0,
    last_result     TEXT NOT NULL DEFAULT '',
    last_failed     INTEGER NOT NULL DEFAULT 0,
    reset_pending   INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_claim ON spawns(node, status, id);`

// DBPath resolves the database file: --db flag > $GARY_DB > XDG > ~/.local/share.
func DBPath(flag string) (string, error) {
	if flag != "" {
		return flag, nil
	}
	if env := os.Getenv("GARY_DB"); env != "" {
		return env, nil
	}
	dir := os.Getenv("XDG_DATA_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(dir, "gary", "gary.db"), nil
}

// Open opens (creating if needed) the DB at path with WAL + foreign keys, migrates.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create db dir: %w", err)
	}
	// _txlock=immediate: recv reads-then-writes in one txn; taking the write lock
	// upfront lets busy_timeout serialize concurrent receivers instead of failing
	// with SQLITE_BUSY_SNAPSHOT on the read→write upgrade.
	db, err := sql.Open("sqlite", "file:"+path+"?_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	if _, err := db.Exec(filesSchema); err != nil {
		return nil, fmt.Errorf("files schema: %w", err)
	}
	if _, err := db.Exec(desksSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("desks schema: %w", err)
	}
	if _, err := db.Exec(stepsSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("steps schema: %w", err)
	}
	if _, err := db.Exec(readMarksSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("read marks schema: %w", err)
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func migrate(db *sql.DB) error {
	if err := ensureColumn(db, "agents", "node", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := ensureColumn(db, "agents", "desk", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := ensureColumn(db, "agents", "role", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	// Before dropSenderFK, so its rebuild can copy the columns across.
	if err := ensureColumn(db, "messages", "channel", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := ensureColumn(db, "messages", "expects_reply", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	if err := ensureColumn(db, "messages", "urgent", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	if err := ensureColumn(db, "spawns", "runtime", "TEXT NOT NULL DEFAULT 'claude'"); err != nil {
		return err
	}
	if err := ensureColumn(db, "spawns", "profile_user", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	// Task #202: a task waiting on something says what, and since when.
	if err := ensureColumn(db, "tasks", "waiting_on", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := ensureColumn(db, "tasks", "waiting_since", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	for _, c := range activityColumns {
		if err := ensureColumn(db, "spawns", c[0], c[1]); err != nil {
			return err
		}
	}
	return dropSenderFK(db)
}

var activityColumns = [][2]string{
	{"turn_msg", "INTEGER NOT NULL DEFAULT 0"},
	{"turn_from", "TEXT NOT NULL DEFAULT ''"},
	{"turn_started", "INTEGER NOT NULL DEFAULT 0"},
	{"step", "TEXT NOT NULL DEFAULT ''"},
	{"step_at", "INTEGER NOT NULL DEFAULT 0"},
	{"last_turn_at", "INTEGER NOT NULL DEFAULT 0"},
	{"last_turn_secs", "INTEGER NOT NULL DEFAULT 0"},
	{"last_result", "TEXT NOT NULL DEFAULT ''"},
	{"last_failed", "INTEGER NOT NULL DEFAULT 0"},
	{"reset_pending", "INTEGER NOT NULL DEFAULT 0"},
}

const messagesTable = `(
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    from_agent    TEXT NOT NULL,
    to_agent      TEXT NOT NULL REFERENCES agents(name) ON DELETE CASCADE,
    body          TEXT NOT NULL,
    channel       TEXT NOT NULL DEFAULT '',
    expects_reply INTEGER NOT NULL DEFAULT 0,
    urgent        INTEGER NOT NULL DEFAULT 0,
    status        TEXT NOT NULL DEFAULT 'pending',
    created_at    INTEGER NOT NULL,
    acked_at      INTEGER
)`

func dropSenderFK(db *sql.DB) error {
	old, err := hasFK(db, "messages", "from_agent")
	if err != nil || !old {
		return err
	}
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys=OFF`); err != nil {
		return fmt.Errorf("migrate messages: %w", err)
	}
	defer conn.ExecContext(ctx, `PRAGMA foreign_keys=ON`)

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, stmt := range []string{
		`CREATE TABLE messages_new ` + messagesTable,
		`INSERT INTO messages_new(id, from_agent, to_agent, body, channel, expects_reply, urgent, status, created_at, acked_at)
		 SELECT id, from_agent, to_agent, body, channel, expects_reply, urgent, status, created_at, acked_at FROM messages`,
		`DROP TABLE messages`,
		`ALTER TABLE messages_new RENAME TO messages`,
		`CREATE INDEX IF NOT EXISTS idx_inbox ON messages(to_agent, status, id)`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("migrate messages: %w", err)
		}
	}
	return tx.Commit()
}

func hasFK(db *sql.DB, table, column string) (bool, error) {
	rows, err := db.Query(`SELECT "from" FROM pragma_foreign_key_list(?)`, table)
	if err != nil {
		return false, fmt.Errorf("inspect %s keys: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var from string
		if err := rows.Scan(&from); err != nil {
			return false, err
		}
		if from == column {
			return true, rows.Err()
		}
	}
	return false, rows.Err()
}

func ensureColumn(db *sql.DB, table, col, decl string) error {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return fmt.Errorf("inspect %s: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		if name == col {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if _, err := db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, col, decl)); err != nil {
		return fmt.Errorf("add %s.%s: %w", table, col, err)
	}
	return nil
}

func (s *Store) Close() error { return s.db.Close() }

// Register upserts an agent, bumping last_seen. Idempotent.
func (s *Store) Register(name, desc string) error { return s.RegisterOn(name, desc, "") }

func (s *Store) RegisterOn(name, desc, node string) error {
	return s.RegisterAgent(AgentSpec{Name: name, Description: desc, Node: node})
}

// Roles an agent can have on its desk. Free text would drift ("orch", "lead");
// the dashboard and an orchestrator's prompt both read these.
var agentRoles = map[string]bool{"orchestrator": true, "worker": true, "art": true, "tester": true, "ops": true}

// RegisterAgent is the full upsert. Node, desk and role are sticky: an empty one
// keeps what is stored, so a node re-registering an agent it runs, or a plain
// `gary register`, never strips its owner (invariant 5).
func (s *Store) RegisterAgent(a AgentSpec) error {
	if strings.TrimSpace(a.Name) == "" {
		return fmt.Errorf("agent name required")
	}
	a.Desk, a.Role = strings.TrimSpace(a.Desk), strings.TrimSpace(a.Role)
	if a.Role != "" && !agentRoles[a.Role] {
		return fmt.Errorf("unknown role %q (want orchestrator, worker, art, tester or ops)", a.Role)
	}
	now := time.Now().Unix()
	_, err := s.db.Exec(`
		INSERT INTO agents(name, description, node, desk, role, created_at, last_seen) VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(name) DO UPDATE SET
			description=excluded.description,
			node=CASE WHEN excluded.node!='' THEN excluded.node ELSE agents.node END,
			desk=CASE WHEN excluded.desk!='' THEN excluded.desk ELSE agents.desk END,
			role=CASE WHEN excluded.role!='' THEN excluded.role ELSE agents.role END,
			last_seen=excluded.last_seen`,
		a.Name, a.Description, a.Node, a.Desk, a.Role, now, now)
	if err != nil {
		return fmt.Errorf("register %q: %w", a.Name, err)
	}
	return nil
}

// Unregister removes an agent; ON DELETE CASCADE drops its queue.
func (s *Store) Unregister(name string) error {
	res, err := s.db.Exec(`DELETE FROM agents WHERE name=?`, name)
	if err != nil {
		return fmt.Errorf("unregister %q: %w", name, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("agent %q not registered", name)
	}
	s.db.Exec(`DELETE FROM steps WHERE agent=?`, name) // its step feed goes with it; best-effort
	return nil
}

func (s *Store) List() ([]Agent, error) {
	rows, err := s.db.Query(`
		SELECT name, description, node, desk, role,
		       (SELECT COUNT(1) FROM messages m WHERE m.to_agent=agents.name AND m.status='pending'),
		       created_at, last_seen
		FROM agents ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list: %w", err)
	}
	defer rows.Close()
	var out []Agent
	for rows.Next() {
		var a Agent
		if err := rows.Scan(&a.Name, &a.Description, &a.Node, &a.Desk, &a.Role, &a.Pending, &a.CreatedAt, &a.LastSeen); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) exists(name string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(1) FROM agents WHERE name=?`, name).Scan(&n)
	return n > 0, err
}

const msgCols = `id, from_agent, to_agent, body, channel, expects_reply, urgent, status, created_at, acked_at`

// queueOrder is the order mail leaves a mailbox: urgent first, FIFO within each
// priority (invariant 1).
const queueOrder = `ORDER BY urgent DESC, id`

type scanner interface{ Scan(...any) error }

func scanMessage(sc scanner, m *Message) error {
	return sc.Scan(&m.ID, &m.From, &m.To, &m.Body, &m.Channel, &m.ExpectsReply, &m.Urgent,
		&m.Status, &m.CreatedAt, &m.AckedAt)
}

// Send enqueues a message after validating both agents and the etiquette guard.
// expectsReply asks for the recipient's turn result back; without it the turn
// ends at the recipient and produces no further message (invariant 10).
func (s *Store) Send(from, to, body string, expectsReply bool) (int64, error) {
	return s.SendMsg(Outgoing{From: from, To: to, Body: body, ExpectsReply: expectsReply})
}

// SendMsg is Send with every option: urgency, and replacing one of your own
// still-pending messages in the same transaction, so the recipient sees either
// the old message or the new one and never both or neither.
func (s *Store) SendMsg(o Outgoing) (int64, error) {
	if err := checkGuard(o.Body); err != nil {
		return 0, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if err := checkDesks(tx, o.From, o.To, s.isPerson); err != nil {
		return 0, err
	}
	if o.Replaces != 0 {
		if err := retract(tx, o.Replaces, o.From); err != nil {
			return 0, err
		}
	}
	id, err := insertMessage(tx, o)
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

func insertMessage(tx *sql.Tx, o Outgoing) (int64, error) {
	res, err := tx.Exec(
		`INSERT INTO messages(from_agent, to_agent, body, expects_reply, urgent, created_at) VALUES(?,?,?,?,?,?)`,
		o.From, o.To, o.Body, o.ExpectsReply, o.Urgent, time.Now().Unix())
	if err != nil {
		return 0, fmt.Errorf("send: %w", err)
	}
	return res.LastInsertId()
}

// Retract cancels a message you sent that nobody has received yet. It becomes
// `retracted` and is never delivered. Only the sender can retract, and only
// while it is still pending: once received, it has been read.
func (s *Store) Retract(id int64, from string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := retract(tx, id, from); err != nil {
		return err
	}
	return tx.Commit()
}

func retract(tx *sql.Tx, id int64, from string) error {
	var sender, status string
	err := tx.QueryRow(`SELECT from_agent, status FROM messages WHERE id=?`, id).Scan(&sender, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: message #%d", ErrNotFound, id)
	}
	if err != nil {
		return fmt.Errorf("retract #%d: %w", id, err)
	}
	if sender != from {
		return fmt.Errorf("%w: message #%d is from %s, not %s; only its sender can retract it", ErrConflict, id, sender, from)
	}
	if status != "pending" {
		return fmt.Errorf("%w: message #%d is already %s, too late to retract", ErrConflict, id, status)
	}
	if _, err := tx.Exec(`UPDATE messages SET status='retracted' WHERE id=?`, id); err != nil {
		return fmt.Errorf("retract #%d: %w", id, err)
	}
	return nil
}

// Inbox returns pending messages for name, FIFO, without consuming them.
func (s *Store) Inbox(name string) ([]Message, error) {
	rows, err := s.db.Query(`
		SELECT `+msgCols+`
		FROM messages WHERE to_agent=? AND status='pending' `+queueOrder, name)
	if err != nil {
		return nil, fmt.Errorf("inbox: %w", err)
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		if err := scanMessage(rows, &m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Recent returns the most recent messages across all agents, newest first,
// for the dashboard's live view. Read-only — does not touch message status.
func (s *Store) Recent(limit int) ([]Message, error) {
	rows, err := s.db.Query(`
		SELECT `+msgCols+`
		FROM messages ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("recent: %w", err)
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		if err := scanMessage(rows, &m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Recv atomically dequeues the next pending message (urgent first, then oldest)
// and marks it acked. Returns (nil, nil) when the queue is empty.
func (s *Store) Recv(name string) (*Message, error) {
	ms, err := s.RecvBatch(name, 1)
	if err != nil || len(ms) == 0 {
		return nil, err
	}
	return &ms[0], nil
}

func (s *Store) RecvWait(ctx context.Context, name string, d time.Duration) (*Message, error) {
	return pollUntil(ctx, d, func() (*Message, error) { return s.Recv(name) })
}

// maxBatch caps how many messages one node turn may fold together.
const maxBatch = 10

// RecvBatch dequeues the next pending message and, in the same transaction,
// up to max-1 more that come straight after it in queue order from the same
// sender, on the same channel, with no reply expected by any of them. That run
// is one train of thought from one agent ("do X", "also Y", "actually Z"), so a
// node hands it to one turn instead of one turn each. A message that expects a
// reply is never folded and never has anything folded into it: its turn's result
// goes back to its sender alone (invariant 10). Every message returned is acked
// in this transaction, exactly as Recv acks one. Empty queue is (nil, nil).
func (s *Store) RecvBatch(name string, max int) ([]Message, error) {
	if max < 1 {
		max = 1
	}
	if max > maxBatch {
		max = maxBatch
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rows, err := tx.Query(`
		SELECT `+msgCols+`
		FROM messages WHERE to_agent=? AND status='pending' `+queueOrder+` LIMIT ?`, name, max)
	if err != nil {
		return nil, fmt.Errorf("recv: %w", err)
	}
	var out []Message
	for rows.Next() {
		var m Message
		if err := scanMessage(rows, &m); err != nil {
			rows.Close()
			return nil, fmt.Errorf("recv: %w", err)
		}
		if len(out) > 0 {
			first := out[0]
			if first.ExpectsReply || m.ExpectsReply || m.From != first.From || m.Channel != first.Channel {
				break
			}
		}
		out = append(out, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("recv: %w", err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	now := time.Now().Unix()
	for i := range out {
		if _, err := tx.Exec(`UPDATE messages SET status='acked', acked_at=? WHERE id=?`, now, out[i].ID); err != nil {
			return nil, fmt.Errorf("ack: %w", err)
		}
		out[i].Status, out[i].AckedAt = "acked", &now
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) RecvBatchWait(ctx context.Context, name string, d time.Duration, max int) ([]Message, error) {
	ms, err := pollUntil(ctx, d, func() (*[]Message, error) {
		ms, err := s.RecvBatch(name, max)
		if err != nil || len(ms) == 0 {
			return nil, err
		}
		return &ms, nil
	})
	if err != nil || ms == nil {
		return nil, err
	}
	return *ms, nil
}

func pollUntil[T any](ctx context.Context, d time.Duration, fn func() (*T, error)) (*T, error) {
	deadline := time.Now().Add(d)
	for {
		v, err := fn()
		if err != nil || v != nil {
			return v, err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, nil
		}
		if remaining > pollTick {
			remaining = pollTick
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(remaining):
		}
	}
}

const pollTick = 200 * time.Millisecond

// CreateChannel upserts a channel. Idempotent, like Register.
func (s *Store) CreateChannel(name, desc string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("channel name required")
	}
	_, err := s.db.Exec(`
		INSERT INTO channels(name, description, created_at) VALUES(?,?,?)
		ON CONFLICT(name) DO UPDATE SET description=excluded.description`,
		name, desc, time.Now().Unix())
	if err != nil {
		return fmt.Errorf("create channel %q: %w", name, err)
	}
	return nil
}

// DeleteChannel removes a channel; ON DELETE CASCADE drops its membership rows.
// Messages already fanned out are untouched — they are ordinary mail by then.
func (s *Store) DeleteChannel(name string) error {
	res, err := s.db.Exec(`DELETE FROM channels WHERE name=?`, name)
	if err != nil {
		return fmt.Errorf("delete channel %q: %w", name, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: channel %q", ErrUnregistered, name)
	}
	return nil
}

// ClearChannel wipes a channel back to a fresh start: it deletes every message
// posted to it, unread ones included, and resets the context of each member that
// is a running agent. This is the one deliberate exception to "a channel owns its
// membership, not its mail": clearing is the operator asking for exactly that.
func (s *Store) ClearChannel(name string) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow(`SELECT COUNT(1) FROM channels WHERE name=?`, name).Scan(&n); err != nil {
		return 0, err
	}
	if n == 0 {
		return 0, fmt.Errorf("%w: channel %q", ErrUnregistered, name)
	}
	res, err := tx.Exec(`DELETE FROM messages WHERE channel=?`, name)
	if err != nil {
		return 0, fmt.Errorf("clear %q: %w", name, err)
	}
	deleted, _ := res.RowsAffected()
	if _, err := tx.Exec(`UPDATE spawns SET reset_pending=1
		WHERE status IN ('queued','claimed','running')
		  AND agent IN (SELECT agent FROM channel_members WHERE channel=?)`, name); err != nil {
		return 0, fmt.Errorf("clear %q: %w", name, err)
	}
	return deleted, tx.Commit()
}

// JoinChannel adds a registered agent to an existing channel. Idempotent.
func (s *Store) JoinChannel(channel, agent string) error {
	if ok, err := s.channelExists(channel); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("%w: channel %q", ErrUnregistered, channel)
	}
	if ok, err := s.exists(agent); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("%w: agent %q", ErrUnregistered, agent)
	}
	_, err := s.db.Exec(`
		INSERT INTO channel_members(channel, agent, joined_at) VALUES(?,?,?)
		ON CONFLICT(channel, agent) DO NOTHING`, channel, agent, time.Now().Unix())
	if err != nil {
		return fmt.Errorf("join %q: %w", channel, err)
	}
	return nil
}

func (s *Store) LeaveChannel(channel, agent string) error {
	res, err := s.db.Exec(`DELETE FROM channel_members WHERE channel=? AND agent=?`, channel, agent)
	if err != nil {
		return fmt.Errorf("leave %q: %w", channel, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("agent %q is not on channel %q", agent, channel)
	}
	return nil
}

func (s *Store) channelExists(name string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(1) FROM channels WHERE name=?`, name).Scan(&n)
	return n > 0, err
}

// Channels lists every channel with its members, both in name order.
func (s *Store) Channels() ([]Channel, error) {
	rows, err := s.db.Query(`SELECT name, description, created_at FROM channels ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("channels: %w", err)
	}
	defer rows.Close()
	byName := map[string]int{}
	var out []Channel
	for rows.Next() {
		var c Channel
		if err := rows.Scan(&c.Name, &c.Description, &c.CreatedAt); err != nil {
			return nil, err
		}
		byName[c.Name] = len(out)
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	mrows, err := s.db.Query(`SELECT channel, agent FROM channel_members ORDER BY channel, agent`)
	if err != nil {
		return nil, fmt.Errorf("channel members: %w", err)
	}
	defer mrows.Close()
	for mrows.Next() {
		var ch, agent string
		if err := mrows.Scan(&ch, &agent); err != nil {
			return nil, err
		}
		if i, ok := byName[ch]; ok {
			out[i].Members = append(out[i].Members, agent)
		}
	}
	return out, mrows.Err()
}

// Post fans a body out to every member of channel except the sender, one message
// each, in a single transaction. A post never expects a reply — that is what
// keeps a channel from turning one message into a members-squared storm of them
// (invariant 10). Returns the ids delivered, oldest first.
func (s *Store) Post(from, channel, body string) ([]int64, error) {
	if err := checkGuard(body); err != nil {
		return nil, err
	}
	if ok, err := s.exists(from); err != nil {
		return nil, err
	} else if !ok {
		return nil, fmt.Errorf("%w: sender %q", ErrUnregistered, from)
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var n int
	if err := tx.QueryRow(`SELECT COUNT(1) FROM channels WHERE name=?`, channel).Scan(&n); err != nil {
		return nil, fmt.Errorf("post: %w", err)
	}
	if n == 0 {
		return nil, fmt.Errorf("%w: channel %q", ErrUnregistered, channel)
	}

	rows, err := tx.Query(`SELECT agent FROM channel_members WHERE channel=? AND agent!=? ORDER BY agent`,
		channel, from)
	if err != nil {
		return nil, fmt.Errorf("post: %w", err)
	}
	var members []string
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			rows.Close()
			return nil, err
		}
		members = append(members, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	now := time.Now().Unix()
	ids := make([]int64, 0, len(members))
	for _, to := range members {
		res, err := tx.Exec(`
			INSERT INTO messages(from_agent, to_agent, body, channel, expects_reply, created_at)
			VALUES(?,?,?,?,0,?)`, from, to, body, channel, now)
		if err != nil {
			return nil, fmt.Errorf("post to %q: %w", to, err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}

func (s *Store) Heartbeat(name, version string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("node name required")
	}
	now := time.Now().Unix()
	_, err := s.db.Exec(`
		INSERT INTO nodes(name, version, created_at, last_seen) VALUES(?,?,?,?)
		ON CONFLICT(name) DO UPDATE SET version=excluded.version, last_seen=excluded.last_seen`,
		name, version, now, now)
	if err != nil {
		return fmt.Errorf("heartbeat %q: %w", name, err)
	}
	return nil
}

func (s *Store) Nodes() ([]Node, error) {
	rows, err := s.db.Query(`SELECT name, version, created_at, last_seen FROM nodes ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("nodes: %w", err)
	}
	defer rows.Close()
	var out []Node
	for rows.Next() {
		var n Node
		if err := rows.Scan(&n.Name, &n.Version, &n.CreatedAt, &n.LastSeen); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *Store) Spawn(spec SpawnSpec) (int64, error) {
	if strings.TrimSpace(spec.Agent) == "" || strings.TrimSpace(spec.Node) == "" || strings.TrimSpace(spec.Repo) == "" {
		return 0, fmt.Errorf("spawn requires agent, node and repo")
	}
	if !spec.Force {
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(1) FROM nodes WHERE name=?`, spec.Node).Scan(&n); err != nil {
			return 0, err
		}
		if n == 0 {
			return 0, fmt.Errorf("%w: node %q (run `gary node --name %s` there, or pass --force)",
				ErrUnregistered, spec.Node, spec.Node)
		}
		var owner string
		err := s.db.QueryRow(`SELECT node FROM agents WHERE name=?`, spec.Agent).Scan(&owner)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		if owner != "" && owner != spec.Node {
			return 0, fmt.Errorf("agent %q already runs on node %q (pass --force to move it)", spec.Agent, owner)
		}
	}
	mode := spec.PermissionMode
	if mode == "" {
		mode = "acceptEdits"
	}
	rt := spec.Runtime
	if rt == "" {
		rt = "claude"
	}
	if rt != "claude" && rt != "codex" && rt != "agy" {
		return 0, fmt.Errorf("unknown runtime %q (want claude, codex or agy)", rt)
	}
	if rt == "agy" && spec.ProfileUser != "" {
		// agy has no managed sign-in profile; never fall back to another account.
		return 0, fmt.Errorf("%w: runtime agy does not support profile_user", ErrGuard)
	}
	now := time.Now().Unix()
	res, err := s.db.Exec(`
		INSERT INTO spawns(agent, node, repo, prompt, model, permission_mode, runtime, profile_user, created_at, updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?)`,
		spec.Agent, spec.Node, spec.Repo, spec.Prompt, spec.Model, mode, rt, spec.ProfileUser, now, now)
	if err != nil {
		return 0, fmt.Errorf("spawn: %w", err)
	}
	return res.LastInsertId()
}

func (s *Store) ClaimSpawn(node string) (*Spawn, error) {
	return s.claimSpawn(node, true)
}

func (s *Store) claimSpawn(node string, cliProfiles bool) (*Spawn, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var sp Spawn
	err = tx.QueryRow(`
		SELECT id, agent, node, repo, prompt, model, permission_mode, runtime, profile_user, COALESCE(session_id,''), created_at
		FROM spawns WHERE node=? AND status='queued' AND (? OR profile_user='') ORDER BY id LIMIT 1`, node, cliProfiles).
		Scan(&sp.ID, &sp.Agent, &sp.Node, &sp.Repo, &sp.Prompt, &sp.Model, &sp.PermissionMode, &sp.Runtime, &sp.ProfileUser, &sp.SessionID, &sp.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("claim: %w", err)
	}
	now := time.Now().Unix()
	if _, err := tx.Exec(`UPDATE spawns SET status='claimed', updated_at=? WHERE id=?`, now, sp.ID); err != nil {
		return nil, fmt.Errorf("claim: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	sp.Status = "claimed"
	sp.UpdatedAt = now
	return &sp, nil
}

// RecoverNode runs when a node starts. One process serves a node name, so a
// starting node is serving nothing: any spawn still claimed or running on it was
// orphaned by a crash, reboot, power loss or restart. Those go back to queued
// with their session kept, so the node re-claims them and each agent resumes its
// context. A spawn that was stopping is finished off as stopped. Without this,
// orphaned spawns stay "running" forever and nobody delivers their mail.
func (s *Store) RecoverNode(node string) (requeued, stopped int64, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	res, err := tx.Exec(`UPDATE spawns SET status='queued', updated_at=?
		WHERE node=? AND status IN ('claimed','running')`, now, node)
	if err != nil {
		return 0, 0, fmt.Errorf("recover %q: %w", node, err)
	}
	requeued, _ = res.RowsAffected()
	res, err = tx.Exec(`UPDATE spawns SET status='stopped', updated_at=?
		WHERE node=? AND status='stopping'`, now, node)
	if err != nil {
		return 0, 0, fmt.Errorf("recover %q: %w", node, err)
	}
	stopped, _ = res.RowsAffected()
	return requeued, stopped, tx.Commit()
}

func (s *Store) ClaimSpawnWait(ctx context.Context, node string, d time.Duration) (*Spawn, error) {
	return pollUntil(ctx, d, func() (*Spawn, error) { return s.ClaimSpawn(node) })
}

func (s *Store) UpdateSpawn(id int64, status, sessionID string, pid int, errMsg string) error {
	_, err := s.db.Exec(`
		UPDATE spawns SET
			status     = CASE WHEN ?!='' THEN ? ELSE status END,
			session_id = CASE WHEN ?!='' THEN ? ELSE session_id END,
			pid        = CASE WHEN ?!=0  THEN ? ELSE pid END,
			error      = CASE WHEN ?!='' THEN ? ELSE error END,
			updated_at = ?
		WHERE id=?`,
		status, status, sessionID, sessionID, pid, pid, errMsg, errMsg, time.Now().Unix(), id)
	if err != nil {
		return fmt.Errorf("update spawn %d: %w", id, err)
	}
	return nil
}

// SetActivity replaces the live turn fields wholesale, so a zero Activity marks
// the agent idle. The last-turn fields are written only when LastTurnAt is set,
// so going idle never erases how the previous turn ended.
func (s *Store) SetActivity(id int64, a Activity) error {
	_, err := s.db.Exec(`
		UPDATE spawns SET
			turn_msg=?, turn_from=?, turn_started=?, step=?, step_at=?,
			last_turn_at   = CASE WHEN ?!=0 THEN ? ELSE last_turn_at END,
			last_turn_secs = CASE WHEN ?!=0 THEN ? ELSE last_turn_secs END,
			last_result    = CASE WHEN ?!=0 THEN ? ELSE last_result END,
			last_failed    = CASE WHEN ?!=0 THEN ? ELSE last_failed END
		WHERE id=?`,
		a.TurnMsg, a.TurnFrom, a.TurnStarted, a.Step, a.StepAt,
		a.LastTurnAt, a.LastTurnAt, a.LastTurnAt, a.LastTurnSecs,
		a.LastTurnAt, a.LastResult, a.LastTurnAt, a.LastFailed, id)
	if err != nil {
		return fmt.Errorf("spawn %d activity: %w", id, err)
	}
	s.logStep(id, a) // the dashboard's step feed; best-effort, never fails the report
	return nil
}

// ResetSession asks an agent to start its next turn in a fresh claude session.
// It is a flag rather than clearing session_id directly, because a turn already
// running would write its session back when it finishes and undo the reset.
func (s *Store) ResetSession(agent string) error {
	res, err := s.db.Exec(`UPDATE spawns SET reset_pending=1
		WHERE agent=? AND status IN ('queued','claimed','running')`, agent)
	if err != nil {
		return fmt.Errorf("reset %q: %w", agent, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("no running spawn for agent %q", agent)
	}
	return nil
}

// TakeReset consumes a pending reset: it reports whether one was asked for and,
// in the same statement, clears the flag and the stored session.
func (s *Store) TakeReset(id int64) (bool, error) {
	res, err := s.db.Exec(`UPDATE spawns SET reset_pending=0, session_id=NULL
		WHERE id=? AND reset_pending=1`, id)
	if err != nil {
		return false, fmt.Errorf("spawn %d reset: %w", id, err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *Store) SpawnStatus(id int64) (string, error) {
	var st string
	err := s.db.QueryRow(`SELECT status FROM spawns WHERE id=?`, id).Scan(&st)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("spawn %d not found", id)
	}
	return st, err
}

func (s *Store) StopSpawn(agent string) error {
	res, err := s.db.Exec(`
		UPDATE spawns SET status='stopping', updated_at=?
		WHERE agent=? AND status IN ('queued','claimed','running')`, time.Now().Unix(), agent)
	if err != nil {
		return fmt.Errorf("stop %q: %w", agent, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("no running spawn for agent %q", agent)
	}
	return nil
}

func (s *Store) Spawns(limit int) ([]Spawn, error) {
	rows, err := s.db.Query(`
		SELECT id, agent, node, repo, prompt, model, permission_mode, runtime, profile_user, status,
		       COALESCE(session_id,''), COALESCE(pid,0), COALESCE(error,''), created_at, updated_at,
		       turn_msg, turn_from, turn_started, step, step_at,
		       last_turn_at, last_turn_secs, last_result, last_failed, reset_pending
		FROM spawns ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("spawns: %w", err)
	}
	defer rows.Close()
	var out []Spawn
	for rows.Next() {
		var sp Spawn
		if err := rows.Scan(&sp.ID, &sp.Agent, &sp.Node, &sp.Repo, &sp.Prompt, &sp.Model,
			&sp.PermissionMode, &sp.Runtime, &sp.ProfileUser, &sp.Status, &sp.SessionID, &sp.PID, &sp.Error, &sp.CreatedAt, &sp.UpdatedAt,
			&sp.TurnMsg, &sp.TurnFrom, &sp.TurnStarted, &sp.Step, &sp.StepAt,
			&sp.LastTurnAt, &sp.LastTurnSecs, &sp.LastResult, &sp.LastFailed, &sp.ResetPending); err != nil {
			return nil, err
		}
		out = append(out, sp)
	}
	return out, rows.Err()
}

// checkGuard is the "no thank-you" send guard: rejects empty and pleasantry-only
// bodies. Heuristic with a known ceiling — stops the obvious flood, not every
// paraphrase. The real guard is the contract agents follow (see CLAUDE.md).
// small deny-pattern by design; do NOT grow this into a classifier.
var pleasantry = regexp.MustCompile(`(?i)^\W*(thanks?( you)?|thx|ty|got it|sounds good|will do|no problem|np|ok(ay)?|cool|great|awesome|nice|perfect|understood|acknowledged|ack|received|roger|cheers|👍|🙏|👌)[\s!.]*$`)

func checkGuard(body string) error {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return fmt.Errorf("%w: empty message", ErrGuard)
	}
	if pleasantry.MatchString(trimmed) {
		return fmt.Errorf("%w: acknowledgement-only message (send only when action or info is needed)", ErrGuard)
	}
	return nil
}
