package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// restartable wraps a fake server; restarts start a new fake process. It records restart events
// and lets tests move the clock.
type restartable struct {
	*MCPServer
	starts int
	events []string
	clock  time.Time
}

func newRestartable(t *testing.T, start func(ctx context.Context) (*MCPClient, error)) *restartable {
	t.Helper()
	c, _, err := startFake(t, "")
	if err != nil {
		t.Fatal(err)
	}
	r := &restartable{clock: time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)}
	if start == nil {
		start = func(context.Context) (*MCPClient, error) {
			c, _, err := startFake(t, "")
			return c, err
		}
	}
	r.MCPServer = NewMCPServer(c, func(ctx context.Context) (*MCPClient, error) {
		r.starts++
		return start(ctx)
	})
	r.now = func() time.Time { return r.clock }
	r.OnRestart = func(server string, done bool, err error) {
		switch {
		case !done:
			r.events = append(r.events, "restarting "+server)
		case err != nil:
			r.events = append(r.events, "failed")
		default:
			r.events = append(r.events, "running")
		}
	}
	return r
}

func (r *restartable) echo() (string, error) {
	return r.CallTool(context.Background(), "echo", json.RawMessage(`{"msg":"hi"}`))
}

// crash makes the current process exit during a call, and waits until it is gone.
func (r *restartable) crash(t *testing.T) error {
	t.Helper()
	c := r.Client()
	_, err := r.CallTool(context.Background(), "crash", json.RawMessage(`{}`))
	for i := 0; i < 100 && !c.gone(); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	return err
}

func TestMCPServerRestartsOnNextCall(t *testing.T) {
	r := newRestartable(t, nil)
	first := r.Client()
	if out, err := r.echo(); err != nil || out != "echo: hi" || r.starts != 0 {
		t.Fatalf("before the crash: %q %v starts=%d", out, err, r.starts)
	}

	// The call during which the server dies fails and is not repeated.
	err := r.crash(t)
	if err == nil || !strings.Contains(err.Error(), "exited") || !strings.Contains(err.Error(), "not repeated") {
		t.Fatalf("crash: %v", err)
	}
	if r.starts != 0 {
		t.Fatal("the server must not be restarted before it is needed")
	}

	// The next call starts a new process and works.
	if out, err := r.echo(); err != nil || out != "echo: hi" {
		t.Fatalf("after the crash: %q %v", out, err)
	}
	if r.starts != 1 || r.Client() == first || strings.Join(r.events, ",") != "restarting fake,running" {
		t.Errorf("starts=%d events=%v", r.starts, r.events)
	}
	if r.Status() != "restarted once" {
		t.Errorf("status %q", r.Status())
	}
	if !first.Exited() {
		t.Error("the old process must be gone")
	}
}

func TestMCPServerRestartLimit(t *testing.T) {
	r := newRestartable(t, nil)
	// Restarts at 0, 4 and 8 minutes; at 12 minutes the first one is out of the window, so it is allowed.
	for i := 0; i < 4; i++ {
		r.crash(t)
		if _, err := r.echo(); err != nil {
			t.Fatalf("restart %d: %v", i+1, err)
		}
		r.clock = r.clock.Add(4 * time.Minute)
	}
	// Now three restarts within 10 minutes (4, 8, 12): the next crash is one too many.
	r.clock = r.clock.Add(-3 * time.Minute)
	r.crash(t)
	_, err := r.echo()
	if err == nil || !strings.Contains(err.Error(), "gave up") || !strings.Contains(err.Error(), "mcp-fake.log") {
		t.Fatalf("over the limit: %v", err)
	}
	starts := r.starts
	r.clock = r.clock.Add(time.Hour)
	if _, err := r.echo(); err == nil || !strings.Contains(err.Error(), "gave up") || r.starts != starts {
		t.Errorf("giving up must stick: %v starts=%d→%d", err, starts, r.starts)
	}
	if r.Status() != "gave up after 4 restarts" {
		t.Errorf("status %q", r.Status())
	}
}

func TestMCPServerRestartFails(t *testing.T) {
	fail := true
	var r *restartable
	r = newRestartable(t, func(context.Context) (*MCPClient, error) {
		if fail {
			return nil, errors.New("exec: npx: not found")
		}
		c, _, err := startFake(t, "")
		return c, err
	})
	r.crash(t)
	_, err := r.echo()
	if err == nil || !strings.Contains(err.Error(), "could not be restarted: exec: npx: not found") {
		t.Fatalf("failed restart: %v", err)
	}
	if strings.Join(r.events, ",") != "restarting fake,failed" {
		t.Errorf("events %v", r.events)
	}
	// The next call tries again (a failed restart counts towards the limit, but does not end it).
	fail = false
	if _, err := r.echo(); err != nil || r.starts != 2 {
		t.Errorf("second try: %v starts=%d", err, r.starts)
	}
}

func TestMCPServerNoRestartAfterClose(t *testing.T) {
	r := newRestartable(t, nil)
	r.crash(t)
	r.Close()
	if _, err := r.echo(); err == nil || !strings.Contains(err.Error(), "shutting down") || r.starts != 0 {
		t.Errorf("after Close: %v starts=%d", err, r.starts)
	}
}

func TestMCPServerRestartCancelled(t *testing.T) {
	r := newRestartable(t, func(ctx context.Context) (*MCPClient, error) {
		<-ctx.Done() // a slow start, e.g. npx downloading
		return nil, ctx.Err()
	})
	r.crash(t)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	if _, err := r.CallTool(ctx, "echo", json.RawMessage(`{}`)); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled restart: %v", err)
	}
}
