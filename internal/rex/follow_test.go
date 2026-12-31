package rex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMain points every rex call of this package at a private server, so that
// no test can reach the server the developer works in.
func TestMain(m *testing.M) { os.Exit(withServer(m.Run)) }

func withServer(run func() int) int {
	dir, err := os.MkdirTemp("", "rex")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(dir)
	os.Setenv("REX_SERVER", "unix://"+dir+"/s.sock")
	os.Setenv("REX_CONFIG", dir+"/init.lua")
	for _, name := range []string{"REX_BLOCK", "REX_SESSION", "REX_CLIENT"} {
		os.Unsetenv(name)
	}
	if _, err := exec.LookPath("rex"); err != nil {
		return run()
	}
	stop, err := startServer(dir)
	defer stop()
	if err != nil {
		panic(err)
	}
	return run()
}

// startServer runs a server on REX_SERVER with its state in dir.
func startServer(dir string) (stop func(), err error) {
	server := exec.Command("rex", "server", "run", "--listen", os.Getenv("REX_SERVER"),
		"--state-dir", dir+"/state", "--restore=false", "--no-fs", "--log-level", "error")
	if err := server.Start(); err != nil {
		return func() {}, err
	}
	stop = func() { server.Process.Signal(os.Interrupt); server.Wait() }
	for range 100 {
		if err = exec.Command("rex", "ls", "--autostart=false").Run(); err == nil {
			return stop, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return stop, fmt.Errorf("the private rex server did not start: %w", err)
}

func rex(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("rex", append([]string{"--autostart=false"}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("rex %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// needsRex skips a test where rex is not installed. CI installs it.
func needsRex(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("rex"); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal(err)
		}
		t.Skip("rex is not installed")
	}
}

// panes is a session with one window of three terminals: a and b to work in,
// and self, which stands for the pane.
type panes struct{ session, self, a, b, dir string }

func newPanes(t *testing.T) panes {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		SessionID string `json:"session_id"`
	}
	decode(t, rex(t, "new", "--shell", "none", "--cwd", dir, "--json", "--", "/bin/sh"), &s)
	t.Cleanup(func() { exec.Command("rex", "kill", s.SessionID, "--autostart=false").Run() })
	p := panes{session: s.SessionID, dir: dir, a: rex(t, "block", "ls", "-s", s.SessionID, "-q", "--short=false")}
	p.b = p.split(t, "/bin/sh")
	p.self = p.split(t, "/bin/sh")
	return p
}

func (p panes) split(t *testing.T, argv ...string) string {
	t.Helper()
	var s struct {
		BlockIDs []string `json:"block_ids"`
	}
	decode(t, rex(t, append([]string{"split", "-s", p.session, "-b", p.a, "--focus=false", "--shell", "none",
		"--env", "XDG_STATE_HOME=" + p.dir, "--cwd", p.dir, "--json", "--"}, argv...)...), &s)
	return s.BlockIDs[0]
}

func decode(t *testing.T, out string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(out), v); err != nil {
		t.Fatalf("%v in %s", err, out)
	}
}

// start runs the script behind prelude for p.self and returns its lines. The
// channel closes when the script ends.
func (p panes) start(t *testing.T, prelude string) <-chan string {
	t.Helper()
	lines := make(chan string, 1000)
	ctx, stop := context.WithCancel(t.Context())
	t.Cleanup(stop)
	go func() {
		defer close(lines)
		err := run(ctx, prelude+followScript, p.self, func(b []byte) { lines <- strings.TrimSpace(string(b)) })
		if ctx.Err() == nil {
			lines <- "ended: " + err.Error()
		}
	}()
	return lines
}

// await reads lines until ok accepts one, and fails the test after three seconds.
func await(t *testing.T, lines <-chan string, what string, ok func(line string, v View) bool) {
	t.Helper()
	timeout := time.After(3 * time.Second)
	last := ""
	for {
		select {
		case line, open := <-lines:
			if !open {
				t.Fatalf("the script ended before: %s; last line: %s", what, last)
			}
			var v View
			json.Unmarshal([]byte(line), &v)
			if ok(line, v) {
				return
			}
			last = line
		case <-timeout:
			t.Fatalf("not within 3 s: %s; last line: %s", what, last)
		}
	}
}

func focused(id string) func(string, View) bool {
	return func(_ string, v View) bool { return len(v.Windows) == 1 && v.Windows[0].FocusedBlockID == id }
}

func TestScriptFollowsTheWindowOfThePane(t *testing.T) {
	needsRex(t)
	t.Parallel()
	p := newPanes(t)
	lines := p.start(t, "")
	await(t, lines, "first state", func(_ string, v View) bool {
		return focused(p.a)("", v) && v.Windows[0].WindowID == v.ActiveWindowID && len(v.Clients) > 0 &&
			v.Dirs[p.a] == p.dir && v.Dirs[p.b] == p.dir
	})

	rex(t, "focus", "-s", p.session, p.b)
	await(t, lines, "focus on b", focused(p.b))

	sub := filepath.Join(p.dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	rex(t, "send", "--submit", "-b", p.b, "cd sub")
	await(t, lines, "cd in b", func(_ string, v View) bool { return v.Dirs[p.b] == sub && v.Dirs[p.a] == p.dir })

	// Any client that attaches gives the event that an app gives.
	client := exec.Command("rex", "--autostart=false", "events", "-s", p.session)
	if err := client.Start(); err != nil {
		t.Fatal(err)
	}
	await(t, lines, "a second client", func(_ string, v View) bool { return len(v.Clients) == 2 })
	client.Process.Signal(os.Interrupt)
	client.Wait()
	await(t, lines, "the second client gone", func(_ string, v View) bool { return len(v.Clients) == 1 })

	rex(t, "zoom", p.b, "--on")
	await(t, lines, "zoom on b", func(_ string, v View) bool { return focused(p.b)("", v) && v.Windows[0].ZoomedBlockID == p.b })

	rex(t, "window", "new", "-s", p.session, "--shell", "none", "--", "/bin/sh")
	await(t, lines, "another active tab", func(_ string, v View) bool {
		return focused(p.b)("", v) && v.ActiveWindowID != v.Windows[0].WindowID
	})
}

func TestScriptRepeatsItsState(t *testing.T) {
	needsRex(t)
	t.Parallel()
	p := newPanes(t)
	lines := p.start(t, `
local every = rex.every
rex.every = function(_, fn) return every(0.2, fn) end
`)
	var first string
	await(t, lines, "a state", func(line string, v View) bool { first = line; return focused(p.a)("", v) && v.Dirs[p.b] == p.dir })
	await(t, lines, "the same state again", func(line string, _ View) bool { return line == first })
}

// countReads makes the script print "read" each time it reads the session.
const countReads = `
local view = rex.session.view
rex.session.view = function(args) print("read") return view(args) end
`

func TestScriptReadsOnceForABurst(t *testing.T) {
	needsRex(t)
	t.Parallel()
	p := newPanes(t)
	lines := p.start(t, countReads+fmt.Sprintf(`
rex.after(1, function()
  for i = 1, 20 do rex.session.focus_block{ block_id = i %% 2 == 0 and %q or %q } end
  print("burst")
end)
`, p.b, p.a))
	await(t, lines, "burst", func(line string, _ View) bool { return line == "burst" })
	time.Sleep(1500 * time.Millisecond)
	var got []string
	for len(lines) > 0 {
		got = append(got, <-lines)
	}
	if len(got) != 2 || got[0] != "read" || !strings.Contains(got[1], `"focused_block_id":"`+p.b) {
		t.Fatalf("lines after 20 focus changes = %q, want one read and its state", got)
	}
}

func TestScriptSeesAChangeDuringTheFirstRead(t *testing.T) {
	needsRex(t)
	t.Parallel()
	p := newPanes(t)
	lines := p.start(t, fmt.Sprintf(`
local view = rex.session.view
rex.session.view = function(args)
  local old = view(args)
  rex.session.view = view
  rex.session.focus_block{ block_id = %q }
  return old
end
`, p.b))
	await(t, lines, "the state before the change", focused(p.a))
	await(t, lines, "the state after the change", focused(p.b))
}

// The focus in the states proves nothing here: each read can fall on the same
// block. The first read comes before the events, so the later ones count.
func TestScriptReadsWhileEventsKeepComing(t *testing.T) {
	needsRex(t)
	t.Parallel()
	p := newPanes(t)
	lines := p.start(t, countReads+fmt.Sprintf(`
local n = 0
rex.every(0.1, function()
  n = n + 1
  rex.session.focus_block{ block_id = n %% 2 == 0 and %q or %q }
end)
`, p.a, p.b))
	for i := range 4 {
		await(t, lines, fmt.Sprintf("read %d during steady events", i+1), func(line string, _ View) bool { return line == "read" })
	}
}

func TestScriptSurvivesABlockThatClosesDuringTheRead(t *testing.T) {
	needsRex(t)
	t.Parallel()
	p := newPanes(t)
	lines := p.start(t, fmt.Sprintf(`
local call = rex.block.call
rex.block.call = function(creator, method, args)
  if args.block_id == %q then rex.call("block.close", { session_id = rex.session_id, block_id = args.block_id }) end
  return call(creator, method, args)
end
`, p.b))
	await(t, lines, "the read in which b closed", func(line string, v View) bool {
		return strings.Contains(line, `"block_id":"`+p.b) && v.Dirs[p.b] == "" && v.Dirs[p.a] == p.dir
	})
	await(t, lines, "a read without b", func(line string, v View) bool {
		return focused(p.a)("", v) && !strings.Contains(line, p.b)
	})
}

func TestScriptTakesTheFirstDirectoryRexKnows(t *testing.T) {
	needsRex(t)
	t.Parallel()
	p := newPanes(t)
	for want, process := range map[string]string{
		"/foreground":  `{ foreground = { cwd = "/foreground" }, child = { cwd = "/child" } }`,
		"/child":       `{ foreground = {}, child = { cwd = "/child" } }`,
		"file://h/pwd": `nil`,
	} {
		lines := p.start(t, `
rex.block.call = function(_, method)
  if method == "process" then return `+process+` end
  return { pwd = "file://h/pwd" }
end
`)
		await(t, lines, want, func(_ string, v View) bool { return v.Dirs[p.b] == want })
	}
}

func TestScriptReadsAWindowWithOnlyFloatingBlocks(t *testing.T) {
	needsRex(t)
	t.Parallel()
	p := newPanes(t)
	for _, id := range []string{p.b, p.self, p.a} {
		rex(t, "api", "call", "-s", p.session, "session.float_block", `{"block_id":"`+id+`","bounds":[0.1,0.1,0.5,0.5]}`)
	}
	await(t, p.start(t, ""), "a state Go can decode", func(line string, v View) bool {
		return json.Unmarshal([]byte(line), &View{}) == nil && v.Dirs[p.a] == p.dir
	})
}

func TestScriptEndsWhenThePaneLeavesTheSession(t *testing.T) {
	needsRex(t)
	t.Parallel()
	p := newPanes(t)
	lines := p.start(t, "")
	await(t, lines, "first state", focused(p.a))
	rex(t, "block", "close", p.self)
	await(t, lines, "the reason", func(line string, _ View) bool {
		return strings.HasPrefix(line, "ended: ") && strings.Contains(line, p.self) && !strings.Contains(line, "Ctrl-C")
	})
}

func TestResolverFollowsThePaneToAnotherSession(t *testing.T) {
	needsRex(t)
	t.Parallel()
	p, other := newPanes(t), newPanes(t)
	r := NewResolver(p.self, "")
	keepFollowing(t, r)
	if s, err := r.Resolve(t.Context()); err != nil || s.CWD != p.dir {
		t.Fatalf("source = %+v, err = %v", s, err)
	}

	rex(t, "window", "move", "-s", p.session, "--to", other.session)
	time.Sleep(time.Second)
	if err := os.Mkdir(filepath.Join(p.dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	rex(t, "send", "--submit", "-b", p.a, "cd sub")
	for range 50 {
		if s, err := r.Resolve(t.Context()); err == nil && s.CWD == filepath.Join(p.dir, "sub") {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("the pane does not see a cd in the session it moved to")
}

// A fake rex, so this test also runs where rex is not installed.
func TestRunPassesLinesAndReportsTheReason(t *testing.T) {
	bin := t.TempDir()
	fake := `#!/bin/sh
[ "$*" = "do --autostart=false --fail-fast -s block:self -b block:self -" ] || { echo "Error: arguments: $*" >&2; exit 2; }
echo "listening: 5 handlers; Ctrl-C to stop" >&2
cat
printf 'cut'
echo "Error: server went away" >&2
exit 4
`
	if err := os.WriteFile(filepath.Join(bin, "rex"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	var got []string
	err := run(t.Context(), "one\ntwo\n", "block:self", func(b []byte) { got = append(got, string(b)) })
	if !slices.Equal(got, []string{"one\n", "two\n"}) {
		t.Fatalf("lines = %q", got)
	}
	if err == nil || err.Error() != "rex do: exit status 4: server went away" {
		t.Fatalf("err = %v", err)
	}
}

func TestRunReportsAServerThatStops(t *testing.T) {
	needsRex(t)
	dir, err := os.MkdirTemp("", "rex")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	t.Setenv("REX_SERVER", "unix://"+dir+"/s.sock")
	stop, err := startServer(dir)
	defer stop()
	if err != nil {
		t.Fatal(err)
	}
	p := newPanes(t)
	lines := p.start(t, "")
	await(t, lines, "first state", focused(p.a))
	stop()
	await(t, lines, "the reason", func(line string, _ View) bool {
		return strings.HasPrefix(line, "ended: ") && strings.Contains(line, "server went away")
	})
}

func TestRunReportsAMissingServer(t *testing.T) {
	needsRex(t)
	t.Setenv("REX_SERVER", "unix://"+t.TempDir()+"/none.sock")
	err := run(t.Context(), followScript, "block:none", func(b []byte) { t.Errorf("line %q", b) })
	if err == nil || !strings.Contains(err.Error(), "no Rex server is running") {
		t.Fatalf("err = %v", err)
	}
}

func TestNoProcessStaysBehind(t *testing.T) {
	needsRex(t)
	bin := filepath.Join(t.TempDir(), "rex-pr-glance")
	if out, err := exec.Command("go", "build", "-o", bin, "../../cmd/rex-pr-glance").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, c := range []struct {
		name  string
		limit time.Duration // the script's heartbeat comes 5 s after its start
		end   func(t *testing.T, block string, pane int)
	}{
		{"quit", 2 * time.Second, func(t *testing.T, block string, _ int) { rex(t, "send-key", "-b", block, "q") }},
		{"closed", 8 * time.Second, func(t *testing.T, block string, _ int) { rex(t, "block", "close", block) }},
		{"killed", 8 * time.Second, func(t *testing.T, _ string, pane int) {
			if err := syscall.Kill(pane, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			p := newPanes(t)
			// The shell stays when the pane is killed, so no hangup reaches the child.
			block := p.split(t, "/bin/sh", "-ic", bin+" view; read wait")
			pane := child(t, "the pane", func() int {
				var r struct {
					Foreground struct {
						PID  int
						Name string
					}
				}
				decode(t, rex(t, "block", "call", "process", "-b", block), &r)
				if r.Foreground.Name != "rex-pr-glance" {
					return 0
				}
				return r.Foreground.PID
			})
			script := child(t, "its rex do", func() int {
				out, _ := exec.Command("pgrep", "-P", strconv.Itoa(pane), "rex").Output()
				pid, _ := strconv.Atoi(strings.TrimSpace(string(out)))
				return pid
			})
			// The setup's last events pass, so only the heartbeat can end a killed pane's script.
			time.Sleep(time.Second)
			c.end(t, block, pane)
			var alive, listed bool
			for end := time.Now().Add(c.limit); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
				alive = !errors.Is(syscall.Kill(script, 0), syscall.ESRCH)
				// Rex lists a client that did not say goodbye for 60 s more.
				listed = c.name == "quit" && regexp.MustCompile(fmt.Sprintf(`"pid":%d\b`, script)).MatchString(
					rex(t, "api", "call", "-s", p.session, "session.list_clients"))
				if !alive && !listed {
					return
				}
			}
			if alive {
				syscall.Kill(script, syscall.SIGKILL)
			}
			t.Fatalf("%s after the pane ended: rex do (pid %d) alive = %v, listed as a client = %v", c.limit, script, alive, listed)
		})
	}
}

// child polls find for a process ID.
func child(t *testing.T, what string, find func() int) int {
	t.Helper()
	for range 50 {
		if pid := find(); pid > 0 {
			return pid
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("%s did not start", what)
	return 0
}
