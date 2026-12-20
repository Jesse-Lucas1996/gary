package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
)

const maxWait = 30 * time.Second

type serveOpts struct {
	addr     string
	token    string
	insecure bool
	api      bool
	dbPath   string
	users    *userStore
	cliLogin *cliLogin
}

func serveHub(s *Store, o serveOpts) error {
	if err := checkBind(o.addr, o.token, o.insecure); err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              o.addr,
		Handler:           hubHandler(s, o),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      maxWait + 30*time.Second,
	}
	announce(o)
	return srv.ListenAndServe()
}

func hubHandler(s *Store, o serveOpts) http.Handler {
	if o.users == nil {
		o.users = &userStore{users: map[string]credential{}}
	}
	if s.isPerson == nil {
		s.isPerson = o.users.exists // dashboard accounts are people; the desk guard never blocks them
	}
	mux := http.NewServeMux()
	if o.api {
		registerAPI(mux, s, o)
		registerUsers(mux, s, o)
		if o.cliLogin != nil {
			o.cliLogin.register(mux, o)
		}
	}
	registerDashboard(mux, s, o)
	registerLogin(mux, o)
	registerPWA(mux)
	return authMiddleware(o, guestGate(s, o, mux))
}

func registerLogin(mux *http.ServeMux, o serveOpts) {
	lim := newLimiter()
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			writeLogin(w, "", http.StatusOK)
		case http.MethodPost:
			ip := clientIP(r)
			if locked, left := lim.locked(ip); locked {
				writeLogin(w, fmt.Sprintf("too many attempts — try again in %ds", int(left.Seconds()+1)),
					http.StatusTooManyRequests)
				return
			}
			if err := r.ParseForm(); err != nil {
				writeLogin(w, "bad request", http.StatusBadRequest)
				return
			}
			user := r.PostFormValue("username")
			if !o.users.verify(user, r.PostFormValue("password")) {
				lim.failed(ip)
				writeLogin(w, "wrong username or password", http.StatusUnauthorized)
				return
			}
			lim.ok(ip)
			http.SetCookie(w, &http.Cookie{
				Name:     sessionCookie,
				Value:    newSession(o.users.sessionKey(o.token, user), user, sessionTTL),
				Path:     "/",
				HttpOnly: true,
				Secure:   isHTTPS(r),
				SameSite: http.SameSiteLaxMode,
				MaxAge:   int(sessionTTL / time.Second),
			})
			w.Header().Set("Location", "./")
			w.WriteHeader(http.StatusFound)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc("/logout", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{
			Name: sessionCookie, Value: "", Path: "/",
			HttpOnly: true, Secure: isHTTPS(r), SameSite: http.SameSiteLaxMode, MaxAge: -1,
		})
		w.Header().Set("Location", "./login")
		w.WriteHeader(http.StatusFound)
	})
}

// pwaFiles is what a phone needs to install the dashboard as an app. A browser
// fetches the manifest and service worker without the session cookie, so these
// are served to anyone; they are static and carry no data.
var pwaFiles = map[string]string{
	"/manifest.webmanifest": "application/manifest+json",
	"/sw.js":                "text/javascript; charset=utf-8",
	"/icon-192.png":         "image/png",
	"/icon-512.png":         "image/png",
	"/icon-maskable.png":    "image/png",
}

func registerPWA(mux *http.ServeMux) {
	for p, ctype := range pwaFiles {
		body, err := pwaFS.ReadFile("pwa" + p)
		if err != nil {
			continue // embedded at build time; unreachable unless pwa/ loses a file
		}
		mux.HandleFunc(p, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", ctype)
			// The worker must be re-checked on every load or an update never lands.
			if p == "/sw.js" {
				w.Header().Set("Cache-Control", "no-cache")
			} else {
				w.Header().Set("Cache-Control", "public, max-age=86400")
			}
			w.Write(body)
		})
	}
}

func writeLogin(w http.ResponseWriter, errMsg string, status int) {
	page := loginHTML
	if errMsg != "" {
		page = bytes.Replace(page, []byte("<!--ERROR-->"),
			[]byte(`<div class="error">`+html.EscapeString(errMsg)+`</div>`), 1)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	w.Write(page)
}

func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func checkBind(addr, token string, insecure bool) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("bad --addr %q: %w", addr, err)
	}
	public, why := isPublicBind(host)
	if public && !insecure {
		return fmt.Errorf(`refusing to bind %s: %s

gary's token can start processes on your machines, so don't put it on the open
internet. Pick one:
  --addr 127.0.0.1:PORT    and reverse-proxy it with TLS (nginx/caddy)
  --addr <tailscale-ip>:PORT   or a LAN/VPN address
  --insecure               if you really mean it (you accept the exposure)`, addr, why)
	}
	if !isLoopback(host) && token == "" {
		return errors.New("a token is required when not bound to loopback:\n" +
			"  gary token new    # writes ~/.config/gary/token\n" +
			"  gary serve --token <secret>")
	}
	return nil
}

func isPublicBind(host string) (bool, string) {
	if host == "" || host == "0.0.0.0" || host == "::" || host == "[::]" {
		return true, "that listens on every interface, including any public one"
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return true, fmt.Sprintf("cannot resolve %q to check whether it is private", host)
	}
	for _, ip := range ips {
		if !isPrivateIP(ip) {
			return true, fmt.Sprintf("%s is a public address", ip)
		}
	}
	return false, ""
}

func isPrivateIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
		return true
	}
	cgnat := net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}
	return cgnat.Contains(ip)
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

func authMiddleware(o serveOpts, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o.users.refresh()
		open := o.token == "" && o.users.empty()
		if _, static := pwaFiles[r.URL.Path]; static || r.URL.Path == "/login" || r.URL.Path == "/logout" {
			next.ServeHTTP(w, r)
			return
		}
		if open || authorized(o, r) {
			next.ServeHTTP(w, r)
			return
		}
		if !o.users.empty() && wantsHTML(r) {
			w.Header().Set("Location", loginTarget(r.URL.Path))
			w.WriteHeader(http.StatusFound)
			return
		}
		writeErr(w, http.StatusUnauthorized, ErrUnauthorized)
	})
}

func authorized(o serveOpts, r *http.Request) bool {
	if o.token != "" && tokenOK(o.token, bearerToken(r)) {
		return true
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		if _, ok := o.users.session(o.token, c.Value); ok {
			return true
		}
	}
	return false
}

func wantsHTML(r *http.Request) bool {
	return r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html")
}

func loginTarget(p string) string {
	if p == "" || strings.HasSuffix(p, "/") {
		return "login"
	}
	return path.Join(strings.Repeat("../", strings.Count(strings.Trim(p, "/"), "/")), "login")
}

func bearerToken(r *http.Request) string {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return strings.TrimPrefix(h, "Bearer ")
	}
	return ""
}

func tokenOK(want, got string) bool {
	return subtle.ConstantTimeCompare([]byte(want), []byte(got)) == 1
}

func registerAPI(mux *http.ServeMux, s *Store, o serveOpts) {
	registerFiles(mux, s)
	handle(mux, "/v1/register", func(r *http.Request) (any, error) {
		var in AgentSpec
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return ok{}, s.RegisterAgent(in)
	})
	handle(mux, "/v1/unregister", func(r *http.Request) (any, error) {
		var in struct{ Name string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return ok{}, s.Unregister(in.Name)
	})
	handle(mux, "/v1/agents", func(r *http.Request) (any, error) {
		return nonNil(s.List())
	})

	handle(mux, "/v1/send", func(r *http.Request) (any, error) {
		var in Outgoing
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		id, err := s.SendMsg(in)
		if err != nil {
			return nil, err
		}
		return map[string]int64{"id": id}, nil
	})
	handle(mux, "/v1/retract", func(r *http.Request) (any, error) {
		var in struct {
			ID   int64  `json:"id"`
			From string `json:"from"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return ok{}, s.Retract(in.ID, in.From)
	})
	handle(mux, "/v1/inbox", func(r *http.Request) (any, error) {
		return nonNil(s.Inbox(r.URL.Query().Get("agent")))
	})
	handle(mux, "/v1/recv", func(r *http.Request) (any, error) {
		var in struct {
			Agent  string `json:"agent"`
			WaitMS int64  `json:"wait_ms"`
			Max    int    `json:"max"` // >0: a node asking for a batch, answered with an array
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		if in.Max > 0 {
			return nonNil(s.RecvBatchWait(r.Context(), in.Agent, waitFor(in.WaitMS), in.Max))
		}
		return pollUntil(r.Context(), waitFor(in.WaitMS), func() (*Message, error) { return s.Recv(in.Agent) })
	})
	registerDesks(mux, s)
	registerSteps(mux, s)
	handle(mux, "/v1/recent", func(r *http.Request) (any, error) {
		return nonNil(s.Recent(intParam(r, "limit", 200)))
	})

	handle(mux, "/v1/channels", func(r *http.Request) (any, error) {
		return nonNil(s.Channels())
	})
	handle(mux, "/v1/channels/new", func(r *http.Request) (any, error) {
		var in struct{ Name, Description string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return ok{}, s.CreateChannel(in.Name, in.Description)
	})
	handle(mux, "/v1/channels/rm", func(r *http.Request) (any, error) {
		var in struct{ Name string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return ok{}, s.DeleteChannel(in.Name)
	})
	handle(mux, "/v1/channels/clear", func(r *http.Request) (any, error) {
		var in struct{ Name string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		n, err := s.ClearChannel(in.Name)
		if err != nil {
			return nil, err
		}
		return map[string]int64{"deleted": n}, nil
	})
	handle(mux, "/v1/channels/join", func(r *http.Request) (any, error) {
		var in struct{ Channel, Agent string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return ok{}, s.JoinChannel(in.Channel, in.Agent)
	})
	handle(mux, "/v1/channels/leave", func(r *http.Request) (any, error) {
		var in struct{ Channel, Agent string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return ok{}, s.LeaveChannel(in.Channel, in.Agent)
	})
	handle(mux, "/v1/post", func(r *http.Request) (any, error) {
		var in struct{ From, Channel, Body string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		ids, err := s.Post(in.From, in.Channel, in.Body)
		if err != nil {
			return nil, err
		}
		if ids == nil {
			ids = []int64{}
		}
		return map[string][]int64{"ids": ids}, nil
	})

	handle(mux, "/v1/nodes", func(r *http.Request) (any, error) {
		return nonNil(s.Nodes())
	})
	handle(mux, "/v1/nodes/heartbeat", func(r *http.Request) (any, error) {
		var in struct{ Name, Version string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return ok{}, s.Heartbeat(in.Name, in.Version)
	})
	handle(mux, "/v1/nodes/claim", func(r *http.Request) (any, error) {
		var in struct {
			Node        string `json:"node"`
			WaitMS      int64  `json:"wait_ms"`
			CLIProfiles bool   `json:"cli_profiles"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return pollUntil(r.Context(), waitFor(in.WaitMS), func() (*Spawn, error) {
			return s.claimSpawn(in.Node, in.CLIProfiles)
		})
	})
	spawn := func(r *http.Request) (any, error) {
		var spec SpawnSpec
		if err := decode(r, &spec); err != nil {
			return nil, err
		}
		if spec.Runtime == "agy" && (spec.ProfileUser != "" || r.URL.Path == "/v1/spawn/profile") {
			return nil, fmt.Errorf("%w: runtime agy does not support profile_user", ErrGuard)
		}
		if spec.ProfileUser != "" || r.URL.Path == "/v1/spawn/profile" {
			if !o.cliLogin.allows(spec.ProfileUser) || spec.Node != o.cliLogin.node || !o.users.exists(spec.ProfileUser) {
				return nil, fmt.Errorf("%w: this account has no CLI profile on that node", ErrGuard)
			}
			rt := spec.Runtime
			if rt == "" {
				rt = "claude"
			}
			if !loginRuntime(rt) {
				return nil, fmt.Errorf("%w: unknown CLI", ErrGuard)
			}
			home, err := cliProfileHome(spec.Node, spec.ProfileUser, rt)
			if err != nil {
				return nil, err
			}
			if !signedInCLIProfile(home) {
				return nil, fmt.Errorf("%w: complete %s sign-in in Gary first", ErrGuard, rt)
			}
		}
		id, err := s.Spawn(spec)
		if err != nil {
			return nil, err
		}
		return map[string]int64{"id": id}, nil
	}
	handle(mux, "/v1/spawn", spawn)
	handle(mux, "/v1/spawn/profile", spawn)
	handle(mux, "/v1/spawns", func(r *http.Request) (any, error) {
		return nonNil(s.Spawns(intParam(r, "limit", 100)))
	})
	handle(mux, "/v1/spawns/get", func(r *http.Request) (any, error) {
		st, err := s.SpawnStatus(int64(intParam(r, "id", 0)))
		if err != nil {
			return nil, err
		}
		return map[string]string{"status": st}, nil
	})
	handle(mux, "/v1/spawns/status", func(r *http.Request) (any, error) {
		var in struct {
			ID        int64  `json:"id"`
			Status    string `json:"status"`
			SessionID string `json:"session_id"`
			PID       int    `json:"pid"`
			Error     string `json:"error"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return ok{}, s.UpdateSpawn(in.ID, in.Status, in.SessionID, in.PID, in.Error)
	})
	handle(mux, "/v1/spawns/activity", func(r *http.Request) (any, error) {
		var in struct {
			ID       int64    `json:"id"`
			Activity Activity `json:"activity"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return ok{}, s.SetActivity(in.ID, in.Activity)
	})
	handle(mux, "/v1/spawns/reset", func(r *http.Request) (any, error) {
		var in struct{ Agent string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return ok{}, s.ResetSession(in.Agent)
	})
	handle(mux, "/v1/nodes/recover", func(r *http.Request) (any, error) {
		var in struct{ Node string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		if in.Node == "" {
			return nil, errors.New("node required")
		}
		rq, st, err := s.RecoverNode(in.Node)
		if err != nil {
			return nil, err
		}
		return map[string]int64{"requeued": rq, "stopped": st}, nil
	})
	handle(mux, "/v1/spawns/take-reset", func(r *http.Request) (any, error) {
		var in struct {
			ID int64 `json:"id"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		taken, err := s.TakeReset(in.ID)
		if err != nil {
			return nil, err
		}
		return map[string]bool{"reset": taken}, nil
	})
	handle(mux, "/v1/spawns/stop", func(r *http.Request) (any, error) {
		var in struct{ Agent string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return ok{}, s.StopSpawn(in.Agent)
	})
}

// registerUsers lets an admin onboard people from the dashboard: add an account
// with a role and a generated password, change a role, reset a password, remove
// one. Guests never get here (guestGate). The hub's own userStore does the write,
// so the change is live at once. An admin can't demote or remove themselves, and
// the last admin can't go, so the dashboard can't lock its own operators out.
func registerUsers(mux *http.ServeMux, s *Store, o serveOpts) {
	handle(mux, "/v1/users", func(r *http.Request) (any, error) {
		out := []userInfo{}
		for _, n := range o.users.names() {
			out = append(out, userInfo{Name: n, Role: o.users.role(n)})
		}
		return out, nil
	})
	handle(mux, "/v1/users/set", func(r *http.Request) (any, error) {
		var in struct {
			Name     string   `json:"name"`
			Role     string   `json:"role"`     // admin|guest; "" keeps an existing account's role, guest for a new one
			Password string   `json:"password"` // "" generates one, returned once
			Channels []string `json:"channels"` // rooms to put a new person in
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		if err := checkRole(in.Role, true); err != nil {
			return nil, err
		}
		exists := o.users.exists(in.Name)
		if in.Role == "" && !exists {
			in.Role = "guest"
		}
		if in.Role != "" {
			if err := mayChange(o, r, in.Name, in.Role); err != nil {
				return nil, err
			}
		}
		pw, generated := in.Password, in.Password == ""
		if generated {
			pw = randomPassword()
		}
		if err := o.users.setWithRole(in.Name, pw, in.Role); err != nil {
			return nil, err
		}
		// A person is addressable like any agent (invariant 3), so register the
		// name before putting it in rooms; a first post would register it anyway.
		if !exists || len(in.Channels) > 0 {
			if err := s.Register(in.Name, "dashboard"); err != nil {
				return nil, err
			}
		}
		for _, c := range in.Channels {
			if err := s.JoinChannel(c, in.Name); err != nil {
				return nil, err
			}
		}
		out := map[string]string{"name": in.Name, "role": o.users.role(in.Name)}
		if generated {
			out["password"] = pw
		}
		return out, nil
	})
	handle(mux, "/v1/users/role", func(r *http.Request) (any, error) {
		var in struct{ Name, Role string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		if err := checkRole(in.Role, false); err != nil {
			return nil, err
		}
		if err := mayChange(o, r, in.Name, in.Role); err != nil {
			return nil, err
		}
		return ok{}, o.users.setGuest(in.Name, in.Role == "guest")
	})
	handle(mux, "/v1/users/rm", func(r *http.Request) (any, error) {
		var in struct{ Name string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		if err := mayChange(o, r, in.Name, ""); err != nil {
			return nil, err
		}
		return ok{}, o.users.remove(in.Name)
	})
}

type userInfo struct {
	Name string `json:"name"`
	Role string `json:"role"`
}

func checkRole(role string, blankOK bool) error {
	if role == "admin" || role == "guest" || (blankOK && role == "") {
		return nil
	}
	return fmt.Errorf("role must be admin or guest, got %q", role)
}

// mayChange refuses the changes that would lock the dashboard out: an admin
// demoting or removing themselves, or the last admin going. role "" is removal.
func mayChange(o serveOpts, r *http.Request, name, role string) error {
	if !o.users.exists(name) || role == "admin" {
		return nil
	}
	if o.users.role(name) != "admin" {
		return nil
	}
	if name == sessionUser(o, r) {
		return fmt.Errorf("you can't demote or remove your own account; ask another admin")
	}
	admins := 0
	for _, n := range o.users.names() {
		if o.users.role(n) == "admin" {
			admins++
		}
	}
	if admins <= 1 {
		return fmt.Errorf("%s is the last admin", name)
	}
	return nil
}

// sessionUser is the signed-in dashboard account, or "" for a token-only client.
func sessionUser(o serveOpts, r *http.Request) string {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return ""
	}
	name, ok := o.users.session(o.token, c.Value)
	if !ok {
		return ""
	}
	return name
}

func registerDashboard(mux *http.ServeMux, s *Store, o serveOpts) {
	dbPath, api := o.dbPath, o.api
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(dashboardHTML)
	})
	registerUsage(mux)
	registerReadMarks(mux, s, o)
	mux.HandleFunc("/api/state", func(w http.ResponseWriter, r *http.Request) {
		agents, err := s.List()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		msgs, err := s.Recent(200)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		nodes, err := s.Nodes()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		spawns, err := s.Spawns(100)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		channels, err := s.Channels()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		tasks, err := s.Tasks(TaskFilter{})
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		locks, err := s.Locks()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		// Who the browser posts as. A signed-in account posts under its own name;
		// a token-only viewer falls back to a shared "dashboard" identity.
		me := sessionUser(o, r)
		guest := me != "" && o.users.isGuest(me) && !(o.token != "" && tokenOK(o.token, bearerToken(r)))
		if me == "" {
			me = "dashboard"
		}
		path := dbPath
		var read map[string]int64 // this login's read marks, for the page to sync with (guests keep theirs locally)
		if !guest {
			if read, err = s.ReadMarks(me); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
		}
		if guest {
			channels, msgs, agents, spawns = guestView(me, channels, msgs, agents, spawns)
			tasks, locks, path = nil, nil, "" // the board is the operators' business
		}
		var profileUsers []string
		var profileNode string
		if !guest && o.cliLogin != nil {
			profileNode = o.cliLogin.node
			for _, user := range o.users.names() {
				if o.cliLogin.allows(user) {
					profileUsers = append(profileUsers, user)
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"agents": nilAsEmpty(agents), "messages": nilAsEmpty(msgs),
			"nodes": nilAsEmpty(nodes), "spawns": nilAsEmpty(spawns),
			"channels": nilAsEmpty(channels), "me": me, "guest": guest, "read": read,
			"tasks": nilAsEmpty(tasks), "locks": nilAsEmpty(locks),
			"db_path": path, "api": api, "login": !o.users.empty(), "stale_after": int64(3 * heartbeatEvery / time.Second),
			"cli_login":        o.cliLogin.available(o, r),
			"cli_profile_node": profileNode, "cli_profile_users": nilAsEmpty(profileUsers),
		})
	})
}

type ok struct {
	OK bool `json:"ok"`
}

func handle(mux *http.ServeMux, path string, fn func(*http.Request) (any, error)) {
	mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		v, err := fn(r)
		if err != nil {
			writeErr(w, statusFor(err), err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	})
}

func statusFor(err error) int {
	switch {
	case errors.Is(err, ErrGuard), errors.Is(err, ErrUnregistered):
		return http.StatusBadRequest
	case errors.Is(err, ErrUnauthorized):
		return http.StatusUnauthorized
	case errors.Is(err, ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, ErrConflict):
		return http.StatusConflict
	case errors.Is(err, context.Canceled):
		return 499
	default:
		return http.StatusInternalServerError
	}
}

func writeErr(w http.ResponseWriter, status int, err error) {
	code := ""
	switch {
	case errors.Is(err, ErrGuard):
		code = "guard"
	case errors.Is(err, ErrUnregistered):
		code = "unregistered"
	case errors.Is(err, ErrUnauthorized):
		code = "unauthorized"
	case errors.Is(err, ErrConflict):
		code = "conflict"
	case errors.Is(err, ErrNotFound):
		code = "not_found"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(errResponse{Error: err.Error(), Code: code})
}

func decode(r *http.Request, v any) error {
	if r.Method != http.MethodPost {
		return fmt.Errorf("%s requires POST", r.URL.Path)
	}
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		return fmt.Errorf("bad request body: %w", err)
	}
	return nil
}

func waitFor(ms int64) time.Duration {
	d := time.Duration(ms) * time.Millisecond
	if d < 0 {
		return 0
	}
	if d > maxWait {
		return maxWait
	}
	return d
}

func intParam(r *http.Request, name string, def int) int {
	if v := r.URL.Query().Get(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func nonNil[T any](v []T, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	return nilAsEmpty(v), nil
}

func nilAsEmpty[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}

func announce(o serveOpts) {
	scheme := "http://"
	host := o.addr
	if strings.HasPrefix(host, ":") {
		host = "localhost" + host
	}
	fmt.Printf("gary hub on %s%s (db: %s)\n", scheme, host, o.dbPath)
	if !o.api {
		fmt.Println("dashboard only — no API. use `gary serve` to accept remote agents.")
		return
	}
	fmt.Println("\nconnect from another machine:")
	fmt.Printf("  export GARY_URL=%s%s\n", scheme, host)
	if o.token != "" {
		fmt.Println("  export GARY_TOKEN=<the token>")
	}
	if o.insecure {
		fmt.Fprintln(os.Stderr, "\nwarning: --insecure — this hub is bound to a public interface.")
	}
}
