package main

import (
	"encoding/json"
	"errors"
	"net/http"
)

// Read marks: what each dashboard login has read, per channel, as the highest post (message) id seen there. The
// page sends one when a channel's posts are on screen and takes the higher of the hub's and its own on every poll,
// so reading on the phone clears the laptop. Per login, so one person's reading never touches another's. A mark
// only ever moves up. sound_marks is the newest post a login's devices have already chimed for, so one post makes
// one sound, not one per open device.
const readMarksSchema = `
CREATE TABLE IF NOT EXISTS read_marks (
    login   TEXT NOT NULL,
    channel TEXT NOT NULL,
    post_id INTEGER NOT NULL,
    PRIMARY KEY (login, channel)
);
CREATE TABLE IF NOT EXISTS sound_marks (
    login   TEXT PRIMARY KEY,
    post_id INTEGER NOT NULL
);`

// ReadMarks is the login's highest read post id per channel.
func (s *Store) ReadMarks(login string) (map[string]int64, error) {
	rows, err := s.db.Query(`SELECT channel, post_id FROM read_marks WHERE login=?`, login)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var ch string
		var id int64
		if err := rows.Scan(&ch, &id); err != nil {
			return nil, err
		}
		out[ch] = id
	}
	return out, rows.Err()
}

// MarkRead raises the login's mark for channel to id; a lower id leaves it as it is.
func (s *Store) MarkRead(login, channel string, id int64) error {
	if login == "" || channel == "" || id <= 0 {
		return errors.New("login, channel and a positive id are required")
	}
	_, err := s.db.Exec(`INSERT INTO read_marks(login, channel, post_id) VALUES(?,?,?)
        ON CONFLICT(login, channel) DO UPDATE SET post_id=excluded.post_id WHERE excluded.post_id > read_marks.post_id`,
		login, channel, id)
	return err
}

// ClaimSound reports whether this device is the first of the login's to chime for post id (and records it).
func (s *Store) ClaimSound(login string, id int64) (bool, error) {
	if login == "" || id <= 0 {
		return false, errors.New("login and a positive id are required")
	}
	res, err := s.db.Exec(`INSERT INTO sound_marks(login, post_id) VALUES(?,?)
        ON CONFLICT(login) DO UPDATE SET post_id=excluded.post_id WHERE excluded.post_id > sound_marks.post_id`,
		login, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// dashboardLogin is who the page reads as: the signed-in account, else the shared token-only "dashboard" identity
// (the same rule as /api/state's "me").
func dashboardLogin(o serveOpts, r *http.Request) string {
	if me := sessionUser(o, r); me != "" {
		return me
	}
	return "dashboard"
}

// POST /api/read {"channel": c, "id": n} raises a mark; POST /api/sound {"id": n} claims a chime. Guests never
// reach either (guestGate lets a guest through only to the paths it lists).
func registerReadMarks(mux *http.ServeMux, s *Store, o serveOpts) {
	mux.HandleFunc("/api/read", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var in struct {
			Channel string `json:"channel"`
			ID      int64  `json:"id"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if err := s.MarkRead(dashboardLogin(o, r), in.Channel, in.ID); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("/api/sound", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var in struct {
			ID int64 `json:"id"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		first, err := s.ClaimSound(dashboardLogin(o, r), in.ID)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]bool{"first": first})
	})
}
