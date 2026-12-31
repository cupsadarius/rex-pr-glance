package rex

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cupsadarius/pr-glance/model"
)

func view(t *testing.T, edit func(*View)) View {
	t.Helper()
	b, err := os.ReadFile("testdata/session.json")
	if err != nil {
		t.Fatal(err)
	}
	var v View
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	if edit != nil {
		edit(&v)
	}
	return v
}

func TestSelectFocusedTerminal(t *testing.T) {
	if got, _ := Select(view(t, nil), "block:glance", "block:claude"); got != "block:editor" {
		t.Fatalf("working = %q, want block:editor", got)
	}
}

func TestSelectKeepsPreviousWhenSelfFocused(t *testing.T) {
	v := view(t, func(v *View) { v.Windows[0].FocusedBlockID = "block:glance" })
	if got, _ := Select(v, "block:glance", "block:claude"); got != "block:claude" {
		t.Fatalf("working = %q, want block:claude", got)
	}
}

func TestSelectFallsBackWhenWorkingClosed(t *testing.T) {
	v := view(t, func(v *View) { v.Windows[0].FocusedBlockID = "block:glance" })
	if got, _ := Select(v, "block:glance", "block:gone"); got != "block:editor" {
		t.Fatalf("working = %q, want block:editor", got)
	}
	// A previous block in another window does not count as this window's.
	if got, _ := Select(v, "block:glance", "block:other"); got != "block:editor" {
		t.Fatalf("working = %q, want block:editor", got)
	}
	alone := view(t, func(v *View) {
		v.Windows[0].FocusedBlockID = "block:glance"
		v.Windows[0].Layers[0].Blocks = v.Windows[0].Layers[0].Blocks[2:]
	})
	if got, _ := Select(alone, "block:glance", ""); got != "" {
		t.Fatalf("working = %q, want none", got)
	}
}

func TestSelectIgnoresNonTerminalFocus(t *testing.T) {
	v := view(t, nil)
	if got, _ := Select(v, "block:other", ""); got != "" {
		t.Fatalf("working = %q, want none: the only other block is not a terminal", got)
	}
}

func TestSelectVisibility(t *testing.T) {
	if _, vis := Select(view(t, nil), "block:glance", ""); !vis {
		t.Fatal("active window with an app client is not visible")
	}
	if _, vis := Select(view(t, func(v *View) { v.ActiveWindowID = "window:w2" }), "block:glance", ""); vis {
		t.Fatal("inactive window is visible")
	}
	cliOnly := view(t, func(v *View) { v.Clients = v.Clients[1:] })
	if _, vis := Select(cliOnly, "block:glance", ""); vis {
		t.Fatal("a session with only CLI clients is visible")
	}
	agentOnly := view(t, func(v *View) { v.Clients[0].Info.Kind = "agent"; v.Clients = v.Clients[:1] })
	if _, vis := Select(agentOnly, "block:glance", ""); vis {
		t.Fatal("a session with only an agent client is visible")
	}
	zoomedOther := view(t, func(v *View) { v.Windows[0].ZoomedBlockID = "block:editor" })
	if _, vis := Select(zoomedOther, "block:glance", ""); vis {
		t.Fatal("the pane is visible while another block is zoomed over it")
	}
	zoomedSelf := view(t, func(v *View) { v.Windows[0].ZoomedBlockID = "block:glance" })
	if _, vis := Select(zoomedSelf, "block:glance", ""); !vis {
		t.Fatal("the zoomed pane is not visible")
	}
}

func TestDecodePWD(t *testing.T) {
	if got := decodePWD("file://Host.local/Users/a%20b/c"); got != "/Users/a b/c" {
		t.Fatalf("got %q", got)
	}
	if got := decodePWD("/plain/path"); got != "/plain/path" {
		t.Fatalf("got %q", got)
	}
}

// state is the session in testdata as one line of JSON, after edit.
func state(t *testing.T, edit func(*View)) string {
	t.Helper()
	b, err := json.Marshal(view(t, edit))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// keepFollowing runs r.Follow until the test ends.
func keepFollowing(t *testing.T, r *Resolver) {
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); r.Follow(ctx) }()
	t.Cleanup(func() { stop(); <-done })
}

func follow(t *testing.T, stream func(context.Context, func([]byte)) error) *Resolver {
	r := NewResolver("block:glance", "")
	r.stream = stream
	keepFollowing(t, r)
	return r
}

// open is a stream that sends lines and then stays open.
func open(lines ...string) func(context.Context, func([]byte)) error {
	return func(ctx context.Context, emit func([]byte)) error {
		for _, l := range lines {
			emit([]byte(l))
		}
		<-ctx.Done()
		return ctx.Err()
	}
}

func TestResolveUsesDirectoryOfWorkingBlock(t *testing.T) {
	dir := t.TempDir()
	for _, reported := range []string{dir, "file://Host.local" + dir} {
		r := follow(t, open(state(t, func(v *View) {
			v.Dirs = map[string]string{"block:editor": reported, "block:claude": "/elsewhere"}
		})))
		s, err := r.Resolve(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if s.CWD != dir || s.PaneID != "block:editor" || !s.Visible || s.EmptyReason != model.NotGit {
			t.Fatalf("source for %q = %+v", reported, s)
		}
	}
}

func TestResolveWithoutWorkingBlock(t *testing.T) {
	r := follow(t, open(state(t, func(v *View) {
		v.Windows[0].Layers[0].Blocks = v.Windows[0].Layers[0].Blocks[2:]
	})))
	s, err := r.Resolve(t.Context())
	if err != nil || s.EmptyReason != model.NoWorkingPane {
		t.Fatalf("source = %+v, err = %v", s, err)
	}
}

func TestResolveKeepsPreviousBlockWhenSelfGetsFocus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := follow(t, open(
			state(t, func(v *View) { v.Windows[0].FocusedBlockID = "block:claude" }),
			state(t, func(v *View) { v.Windows[0].FocusedBlockID = "block:glance" }),
		))
		synctest.Wait()
		if s, err := r.Resolve(t.Context()); err != nil || s.PaneID != "block:claude" {
			t.Fatalf("source = %+v, err = %v", s, err)
		}
	})
}

func TestResolveStartsWithTheInitialBlock(t *testing.T) {
	r := NewResolver("block:glance", "block:claude")
	r.stream = open(state(t, func(v *View) { v.Windows[0].FocusedBlockID = "block:glance" }))
	keepFollowing(t, r)
	if s, err := r.Resolve(t.Context()); err != nil || s.PaneID != "block:claude" {
		t.Fatalf("source = %+v, err = %v", s, err)
	}
}

func TestUnreadableLineDoesNotStopTheStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cut := state(t, nil)[:40]
		r := follow(t, open(cut, "not json",
			state(t, func(v *View) { v.Windows[0].FocusedBlockID = "block:claude" })))
		synctest.Wait()
		if s, err := r.Resolve(t.Context()); err != nil || s.PaneID != "block:claude" {
			t.Fatalf("source = %+v, err = %v", s, err)
		}
	})
}

func TestResolveReportsUnreadableLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		good := state(t, nil)
		for _, lines := range [][]string{{"not json"}, {good, `{"windows":{}}`}} {
			r := follow(t, open(lines...))
			synctest.Wait()
			if _, err := r.Resolve(t.Context()); err == nil || !strings.Contains(err.Error(), "decode rex state") {
				t.Fatalf("err after %q = %v", lines, err)
			}
		}
	})
}

func TestResolveWaitsForTheFirstState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := follow(t, func(ctx context.Context, emit func([]byte)) error {
			time.Sleep(3 * time.Second)
			return open(state(t, nil))(ctx, emit)
		})
		for _, want := range []error{context.DeadlineExceeded, nil} {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			s, err := r.Resolve(ctx)
			cancel()
			if !errors.Is(err, want) || (want == nil && s.PaneID != "block:editor") {
				t.Fatalf("source = %+v, err = %v, want err %v", s, err, want)
			}
		}
	})
}

func TestFollowRestartsWithGrowingDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		away := errors.New("server went away")
		var starts []time.Duration
		began := time.Now()
		r := follow(t, func(_ context.Context, emit func([]byte)) error {
			starts = append(starts, time.Since(began)/time.Second)
			emit([]byte(state(t, nil)))
			return away
		})
		time.Sleep(50 * time.Second)
		synctest.Wait()
		if s, err := r.Resolve(t.Context()); err != nil || s.PaneID != "block:editor" {
			t.Fatalf("last state was not kept: source = %+v, err = %v", s, err)
		}
		time.Sleep(150 * time.Second)
		synctest.Wait()
		// Delays of 1, 2, 4, 8, 16, 32 and then 60 seconds.
		if want := []time.Duration{0, 1, 3, 7, 15, 31, 63, 123, 183}; !slices.Equal(starts, want) {
			t.Fatalf("starts = %d, want %d", starts, want)
		}
		if _, err := r.Resolve(t.Context()); !errors.Is(err, away) {
			t.Fatalf("err = %v, want %v: the runs keep failing", err, away)
		}
	})
}

func TestFollowResetsDelayAfterLongRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var starts []time.Duration
		began := time.Now()
		follow(t, func(ctx context.Context, emit func([]byte)) error {
			starts = append(starts, time.Since(began)/time.Second)
			if len(starts) == 4 {
				time.Sleep(time.Hour)
			}
			if len(starts) == 5 {
				<-ctx.Done()
			}
			return errors.New("server went away")
		})
		time.Sleep(2 * time.Hour)
		synctest.Wait()
		if want := []time.Duration{0, 1, 3, 7, 7 + 3600 + 1}; !slices.Equal(starts, want) {
			t.Fatalf("starts = %d, want %d", starts, want)
		}
	})
}

func TestResolveReportsRunWithoutState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gone := errors.New("no Rex server is running")
		runs := 0
		r := follow(t, func(ctx context.Context, emit func([]byte)) error {
			if runs++; runs == 2 {
				return open(state(t, nil))(ctx, emit)
			}
			return gone
		})
		synctest.Wait()
		if _, err := r.Resolve(t.Context()); !errors.Is(err, gone) {
			t.Fatalf("err = %v, want %v", err, gone)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if s, err := r.Resolve(t.Context()); err != nil || s.PaneID != "block:editor" {
			t.Fatalf("source = %+v, err = %v", s, err)
		}
	})
}
