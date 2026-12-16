package main

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Step history: the last few steps each agent took, so the dashboard can show a
// live feed of what a worker has been doing, not only the step it is on now.
// SetActivity appends to it; the table keeps maxSteps rows per agent, pruned on
// every insert, so it never needs a purge. It is best-effort exactly like the
// activity report it rides on: a failed write is logged and never fails the
// report, let alone the turn. Because the write happens inside Store.SetActivity,
// a hub and a local file record the same history (invariant 7).

const stepsSchema = `
CREATE TABLE IF NOT EXISTS steps (
    id       INTEGER PRIMARY KEY AUTOINCREMENT,
    agent    TEXT NOT NULL,
    spawn_id INTEGER NOT NULL,
    turn_msg INTEGER NOT NULL DEFAULT 0,
    kind     TEXT NOT NULL DEFAULT 'step',  -- step | end (a turn finishing)
    step     TEXT NOT NULL,
    failed   INTEGER NOT NULL DEFAULT 0,
    at       INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_steps ON steps(agent, id);`

// maxSteps is how many steps an agent keeps. A feed, not a transcript.
const maxSteps = 50

type StepEntry struct {
	ID      int64  `json:"id"`
	Agent   string `json:"agent"`
	SpawnID int64  `json:"spawn_id"`
	TurnMsg int64  `json:"turn_msg,omitempty"`
	Kind    string `json:"kind"` // step | end
	Step    string `json:"step"`
	Failed  bool   `json:"failed,omitempty"`
	At      int64  `json:"at"`
}

// recordStep appends what a SetActivity report adds to the feed: the new step
// of a live turn, or how a turn ended. Going idle (a zero Activity) adds nothing,
// and the same step reported twice in a row is kept once.
func (s *Store) recordStep(spawnID int64, a Activity) error {
	var e StepEntry
	switch {
	case a.LastTurnAt != 0:
		e = StepEntry{Kind: "end", Step: clip(firstLine(a.LastResult), maxStep), Failed: a.LastFailed, At: a.LastTurnAt}
		if e.Step == "" {
			e.Step = "turn finished"
		}
	case a.Step != "":
		e = StepEntry{Kind: "step", Step: a.Step, TurnMsg: a.TurnMsg, At: a.StepAt}
	default:
		return nil
	}
	if e.At == 0 {
		e.At = time.Now().Unix()
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var agent string
	if err := tx.QueryRow(`SELECT agent FROM spawns WHERE id=?`, spawnID).Scan(&agent); err != nil {
		return fmt.Errorf("spawn %d: %w", spawnID, err)
	}
	var lastKind, lastStep string
	var lastTurn int64
	err = tx.QueryRow(`SELECT kind, step, turn_msg FROM steps WHERE agent=? ORDER BY id DESC LIMIT 1`, agent).
		Scan(&lastKind, &lastStep, &lastTurn)
	if err == nil && lastKind == e.Kind && lastStep == e.Step && lastTurn == e.TurnMsg {
		return nil
	}
	if _, err := tx.Exec(`INSERT INTO steps(agent, spawn_id, turn_msg, kind, step, failed, at) VALUES(?,?,?,?,?,?,?)`,
		agent, spawnID, e.TurnMsg, e.Kind, e.Step, e.Failed, e.At); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM steps WHERE agent=? AND id <= (
		SELECT id FROM steps WHERE agent=? ORDER BY id DESC LIMIT 1 OFFSET ?)`, agent, agent, maxSteps); err != nil {
		return err
	}
	return tx.Commit()
}

// logStep records a step without letting a failure reach the caller.
func (s *Store) logStep(spawnID int64, a Activity) {
	if err := s.recordStep(spawnID, a); err != nil {
		fmt.Fprintf(os.Stderr, "gary: step history for spawn %d: %v\n", spawnID, err)
	}
}

// Steps is an agent's recent steps, newest first.
func (s *Store) Steps(agent string, limit int) ([]StepEntry, error) {
	if limit <= 0 || limit > maxSteps {
		limit = maxSteps
	}
	rows, err := s.db.Query(`SELECT id, agent, spawn_id, turn_msg, kind, step, failed, at
		FROM steps WHERE agent=? ORDER BY id DESC LIMIT ?`, agent, limit)
	if err != nil {
		return nil, fmt.Errorf("steps: %w", err)
	}
	defer rows.Close()
	var out []StepEntry
	for rows.Next() {
		var e StepEntry
		if err := rows.Scan(&e.ID, &e.Agent, &e.SpawnID, &e.TurnMsg, &e.Kind, &e.Step, &e.Failed, &e.At); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func registerSteps(mux *http.ServeMux, s *Store) {
	handle(mux, "/v1/steps", func(r *http.Request) (any, error) {
		agent := strings.TrimSpace(r.URL.Query().Get("agent"))
		if agent == "" {
			return nil, fmt.Errorf("agent required")
		}
		return nonNil(s.Steps(agent, intParam(r, "limit", maxSteps)))
	})
}

func (c *Client) Steps(agent string, limit int) ([]StepEntry, error) {
	q := url.Values{"agent": {agent}, "limit": {strconv.Itoa(limit)}}
	var out []StepEntry
	return out, c.getJSON("GET", "/v1/steps?"+q.Encode(), nil, &out, reqTimeout)
}
