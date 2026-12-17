package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func readOf(t *testing.T, c *http.Client, base string) map[string]int64 {
	t.Helper()
	resp, err := c.Get(base + "/api/state")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var st struct {
		Read map[string]int64 `json:"read"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		t.Fatal(err)
	}
	return st.Read
}

// A mark only moves up, and is kept per login.
func TestReadMarksOnlyMoveUpPerLogin(t *testing.T) {
	s := testStore(t)
	for _, step := range []struct {
		login string
		id    int64
	}{{"admin", 5}, {"admin", 3}, {"admin", 9}, {"nick", 2}} {
		if err := s.MarkRead(step.login, "orch-jesse", step.id); err != nil {
			t.Fatal(err)
		}
	}
	a, _ := s.ReadMarks("admin")
	n, _ := s.ReadMarks("nick")
	if a["orch-jesse"] != 9 || n["orch-jesse"] != 2 {
		t.Fatalf("admin %v nick %v, want 9 and 2", a, n)
	}
	if err := s.MarkRead("admin", "orch-jesse", 0); err == nil {
		t.Fatal("a zero id should be refused")
	}
}

// Two devices signed in as one login see each other's reading; a second login and a guest don't, and a guest
// can't write a mark at all.
func TestReadMarksSyncAcrossOneLoginsSessions(t *testing.T) {
	users := testUsers(t, "admin", "test-password")
	for _, u := range []string{"jesse2", "nick"} {
		if err := users.set(u, u+"-password"); err != nil {
			t.Fatal(err)
		}
	}
	if err := users.setGuest("nick", true); err != nil {
		t.Fatal(err)
	}
	s := testStore(t)
	srv := httptest.NewServer(hubHandler(s, serveOpts{token: testToken, api: true, users: users}))
	t.Cleanup(srv.Close)
	guest := adminBrowser(t, srv, "nick", "nick-password")
	phone := adminBrowser(t, srv, "admin", "test-password")
	laptop := adminBrowser(t, srv, "admin", "test-password")
	other := adminBrowser(t, srv, "jesse2", "jesse2-password")
	if code := postJSON(t, phone, srv.URL+"/api/read", map[string]any{"channel": "shared", "id": 7}, nil); code != 200 {
		t.Fatalf("mark read: %d", code)
	}
	if got := readOf(t, laptop, srv.URL)["shared"]; got != 7 {
		t.Fatalf("the laptop should see the phone's read mark 7, got %d", got)
	}
	postJSON(t, laptop, srv.URL+"/api/read", map[string]any{"channel": "shared", "id": 4}, nil) // an older view
	if got := readOf(t, phone, srv.URL)["shared"]; got != 7 {
		t.Fatalf("a lower mark must not move it back: %d", got)
	}
	if got := readOf(t, other, srv.URL)["shared"]; got != 0 {
		t.Fatalf("another login must not see admin's reading: %d", got)
	}
	if code := postJSON(t, guest, srv.URL+"/api/read", map[string]any{"channel": "shared", "id": 99}, nil); code != http.StatusForbidden {
		t.Fatalf("a guest wrote a read mark: %d", code)
	}
	if m, _ := s.ReadMarks("nick"); len(m) != 0 {
		t.Fatalf("guest marks stored: %v", m)
	}
	// One chime per post across a login's devices.
	var first struct{ First bool }
	postJSON(t, phone, srv.URL+"/api/sound", map[string]any{"id": 12}, &first)
	var second struct{ First bool }
	postJSON(t, laptop, srv.URL+"/api/sound", map[string]any{"id": 12}, &second)
	var theirs struct{ First bool }
	postJSON(t, other, srv.URL+"/api/sound", map[string]any{"id": 12}, &theirs)
	if !first.First || second.First || !theirs.First {
		t.Fatalf("chime claims: phone %v laptop %v other login %v, want true false true", first.First, second.First, theirs.First)
	}
}
