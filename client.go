package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type Client struct {
	base  string
	token string
	hc    *http.Client
}

func NewClient(base, token string) *Client {
	return &Client{
		base:  strings.TrimSuffix(base, "/"),
		token: token,
		hc:    &http.Client{},
	}
}

func (c *Client) Close() error { return nil }

type errResponse struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

func (e errResponse) toError() error {
	switch e.Code {
	case "guard":
		return fmt.Errorf("%w: %s", ErrGuard, strings.TrimPrefix(e.Error, ErrGuard.Error()+": "))
	case "unregistered":
		return fmt.Errorf("%w: %s", ErrUnregistered, strings.TrimPrefix(e.Error, ErrUnregistered.Error()+": "))
	case "unauthorized":
		return fmt.Errorf("%w: %s", ErrUnauthorized, e.Error)
	case "conflict":
		return fmt.Errorf("%w: %s", ErrConflict, strings.TrimPrefix(e.Error, ErrConflict.Error()+": "))
	case "not_found":
		return fmt.Errorf("%w: %s", ErrNotFound, strings.TrimPrefix(e.Error, ErrNotFound.Error()+": "))
	default:
		return errors.New(e.Error)
	}
}

func (c *Client) do(method, path string, in any, timeout time.Duration) ([]byte, error) {
	return c.doCtx(context.Background(), method, path, in, timeout)
}

func (c *Client) doCtx(ctx context.Context, method, path string, in any, timeout time.Duration) ([]byte, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("hub %s: %w", c.base, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		var e errResponse
		if json.Unmarshal(raw, &e) == nil && e.Error != "" {
			return nil, e.toError()
		}
		return nil, fmt.Errorf("hub %s: %s: %s", c.base, resp.Status, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}

func (c *Client) getJSON(method, path string, in, out any, timeout time.Duration) error {
	raw, err := c.do(method, path, in, timeout)
	if err != nil {
		return err
	}
	if out == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func (c *Client) RegisterOn(name, desc, node string) error {
	return c.RegisterAgent(AgentSpec{Name: name, Description: desc, Node: node})
}

func (c *Client) RegisterAgent(a AgentSpec) error {
	return c.getJSON("POST", "/v1/register", a, nil, reqTimeout)
}

func (c *Client) Unregister(name string) error {
	return c.getJSON("POST", "/v1/unregister", map[string]string{"name": name}, nil, reqTimeout)
}

func (c *Client) List() ([]Agent, error) {
	var out []Agent
	return out, c.getJSON("GET", "/v1/agents", nil, &out, reqTimeout)
}

func (c *Client) Send(from, to, body string, expectsReply bool) (int64, error) {
	return c.SendMsg(Outgoing{From: from, To: to, Body: body, ExpectsReply: expectsReply})
}

func (c *Client) SendMsg(o Outgoing) (int64, error) {
	var out struct {
		ID int64 `json:"id"`
	}
	err := c.getJSON("POST", "/v1/send", o, &out, reqTimeout)
	return out.ID, err
}

func (c *Client) Retract(id int64, from string) error {
	return c.getJSON("POST", "/v1/retract", map[string]any{"id": id, "from": from}, nil, reqTimeout)
}

func (c *Client) NewTask(spec TaskSpec) (Task, error) {
	var t Task
	return t, c.getJSON("POST", "/v1/tasks/new", spec, &t, reqTimeout)
}

func (c *Client) SetTaskStatus(id int64, status, result, from, on string) (Task, error) {
	var t Task
	return t, c.getJSON("POST", "/v1/tasks/status",
		map[string]any{"id": id, "status": status, "result": result, "from": from, "on": on}, &t, reqTimeout)
}

func (c *Client) GetTask(id int64) (Task, error) {
	var t Task
	return t, c.getJSON("GET", "/v1/tasks/get?id="+strconv.FormatInt(id, 10), nil, &t, reqTimeout)
}

func (c *Client) Tasks(f TaskFilter) ([]Task, error) {
	q := url.Values{}
	if f.Desk != "" {
		q.Set("desk", f.Desk)
	}
	if f.To != "" {
		q.Set("to", f.To)
	}
	if f.Open {
		q.Set("open", "1")
	}
	var out []Task
	return out, c.getJSON("GET", "/v1/tasks?"+q.Encode(), nil, &out, reqTimeout)
}

func (c *Client) AcquireLock(name, by string, ttl time.Duration, note string) (Lock, error) {
	var l Lock
	return l, c.getJSON("POST", "/v1/locks/acquire",
		map[string]any{"name": name, "by": by, "ttl_secs": int64(ttl / time.Second), "note": note}, &l, reqTimeout)
}

func (c *Client) ReleaseLock(name, by string, force bool) error {
	return c.getJSON("POST", "/v1/locks/release",
		map[string]any{"name": name, "by": by, "force": force}, nil, reqTimeout)
}

func (c *Client) Locks() ([]Lock, error) {
	var out []Lock
	return out, c.getJSON("GET", "/v1/locks", nil, &out, reqTimeout)
}

func (c *Client) CreateChannel(name, desc string) error {
	return c.getJSON("POST", "/v1/channels/new",
		map[string]string{"name": name, "description": desc}, nil, reqTimeout)
}

func (c *Client) DeleteChannel(name string) error {
	return c.getJSON("POST", "/v1/channels/rm", map[string]string{"name": name}, nil, reqTimeout)
}

func (c *Client) ClearChannel(name string) (int64, error) {
	var out struct {
		Deleted int64 `json:"deleted"`
	}
	return out.Deleted, c.getJSON("POST", "/v1/channels/clear", map[string]string{"name": name}, &out, reqTimeout)
}

func (c *Client) JoinChannel(channel, agent string) error {
	return c.getJSON("POST", "/v1/channels/join",
		map[string]string{"channel": channel, "agent": agent}, nil, reqTimeout)
}

func (c *Client) LeaveChannel(channel, agent string) error {
	return c.getJSON("POST", "/v1/channels/leave",
		map[string]string{"channel": channel, "agent": agent}, nil, reqTimeout)
}

func (c *Client) Channels() ([]Channel, error) {
	var out []Channel
	return out, c.getJSON("GET", "/v1/channels", nil, &out, reqTimeout)
}

func (c *Client) Post(from, channel, body string) ([]int64, error) {
	var out struct {
		IDs []int64 `json:"ids"`
	}
	err := c.getJSON("POST", "/v1/post",
		map[string]string{"from": from, "channel": channel, "body": body}, &out, reqTimeout)
	return out.IDs, err
}

func (c *Client) Inbox(name string) ([]Message, error) {
	var out []Message
	return out, c.getJSON("GET", "/v1/inbox?agent="+url.QueryEscape(name), nil, &out, reqTimeout)
}

func (c *Client) Recv(name string) (*Message, error) {
	return c.RecvWait(context.Background(), name, 0)
}

func (c *Client) RecvWait(ctx context.Context, name string, d time.Duration) (*Message, error) {
	raw, err := c.doCtx(ctx, "POST", "/v1/recv",
		map[string]any{"agent": name, "wait_ms": d.Milliseconds()}, d+reqTimeout)
	if err != nil {
		return nil, err
	}
	return decodeNullable[Message](raw)
}

// RecvBatchWait asks /v1/recv for up to max messages. A hub that knows
// batching answers with an array; an older one ignores max and answers with one
// message, which is a batch of one. Either way the node gets what it can run.
func (c *Client) RecvBatchWait(ctx context.Context, name string, d time.Duration, max int) ([]Message, error) {
	raw, err := c.doCtx(ctx, "POST", "/v1/recv",
		map[string]any{"agent": name, "wait_ms": d.Milliseconds(), "max": max}, d+reqTimeout)
	if err != nil {
		return nil, err
	}
	if t := bytes.TrimSpace(raw); len(t) > 0 && t[0] == '[' {
		var ms []Message
		if err := json.Unmarshal(t, &ms); err != nil {
			return nil, err
		}
		return ms, nil
	}
	m, err := decodeNullable[Message](raw)
	if err != nil || m == nil {
		return nil, err
	}
	return []Message{*m}, nil
}

func (c *Client) Recent(limit int) ([]Message, error) {
	var out []Message
	return out, c.getJSON("GET", "/v1/recent?limit="+strconv.Itoa(limit), nil, &out, reqTimeout)
}

func (c *Client) Heartbeat(name, version string) error {
	return c.getJSON("POST", "/v1/nodes/heartbeat",
		map[string]string{"name": name, "version": version}, nil, reqTimeout)
}

func (c *Client) Nodes() ([]Node, error) {
	var out []Node
	return out, c.getJSON("GET", "/v1/nodes", nil, &out, reqTimeout)
}

func (c *Client) Spawn(spec SpawnSpec) (int64, error) {
	var out struct {
		ID int64 `json:"id"`
	}
	path := "/v1/spawn"
	if spec.ProfileUser != "" {
		path += "/profile"
	}
	return out.ID, c.getJSON("POST", path, spec, &out, reqTimeout)
}

func (c *Client) ClaimSpawnWait(ctx context.Context, node string, d time.Duration) (*Spawn, error) {
	raw, err := c.doCtx(ctx, "POST", "/v1/nodes/claim",
		map[string]any{"node": node, "wait_ms": d.Milliseconds(), "cli_profiles": true}, d+reqTimeout)
	if err != nil {
		return nil, err
	}
	return decodeNullable[Spawn](raw)
}

func (c *Client) UpdateSpawn(id int64, status, sessionID string, pid int, errMsg string) error {
	return c.getJSON("POST", "/v1/spawns/status", map[string]any{
		"id": id, "status": status, "session_id": sessionID, "pid": pid, "error": errMsg,
	}, nil, reqTimeout)
}

func (c *Client) SpawnStatus(id int64) (string, error) {
	var out struct {
		Status string `json:"status"`
	}
	return out.Status, c.getJSON("GET", "/v1/spawns/get?id="+strconv.FormatInt(id, 10), nil, &out, reqTimeout)
}

func (c *Client) SetActivity(id int64, a Activity) error {
	return c.getJSON("POST", "/v1/spawns/activity", map[string]any{"id": id, "activity": a}, nil, reqTimeout)
}

func (c *Client) ResetSession(agent string) error {
	return c.getJSON("POST", "/v1/spawns/reset", map[string]string{"agent": agent}, nil, reqTimeout)
}

func (c *Client) RecoverNode(node string) (int64, int64, error) {
	var out struct {
		Requeued int64 `json:"requeued"`
		Stopped  int64 `json:"stopped"`
	}
	err := c.getJSON("POST", "/v1/nodes/recover", map[string]string{"node": node}, &out, reqTimeout)
	return out.Requeued, out.Stopped, err
}

func (c *Client) TakeReset(id int64) (bool, error) {
	var out struct {
		Reset bool `json:"reset"`
	}
	return out.Reset, c.getJSON("POST", "/v1/spawns/take-reset", map[string]int64{"id": id}, &out, reqTimeout)
}

func (c *Client) StopSpawn(agent string) error {
	return c.getJSON("POST", "/v1/spawns/stop", map[string]string{"agent": agent}, nil, reqTimeout)
}

func (c *Client) Spawns(limit int) ([]Spawn, error) {
	var out []Spawn
	return out, c.getJSON("GET", "/v1/spawns?limit="+strconv.Itoa(limit), nil, &out, reqTimeout)
}

const reqTimeout = 30 * time.Second

func decodeNullable[T any](raw []byte) (*T, error) {
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	return &v, nil
}
