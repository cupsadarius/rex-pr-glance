// Package rex finds the terminal block the user works in, through the rex CLI.
package rex

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sync"

	"github.com/cupsadarius/pr-glance/glance"
	"github.com/cupsadarius/pr-glance/model"
)

const terminal = "com.superlogical.terminal.shell"

// View is the state follow.lua prints: the session as `rex session inspect
// --json` shows it, with only the pane's own window.
type View struct {
	ActiveWindowID string `json:"active_window_id"`
	Clients        []struct {
		Info struct {
			Kind string `json:"kind"`
		} `json:"info"`
	} `json:"clients"`
	Windows []struct {
		WindowID       string `json:"window_id"`
		FocusedBlockID string `json:"focused_block_id"`
		ZoomedBlockID  string `json:"zoomed_block_id"`
		Layers         []struct {
			Blocks []struct {
				BlockID string `json:"block_id"`
				Flavor  string `json:"flavor"`
			} `json:"blocks"`
		} `json:"layers"`
	} `json:"windows"`
	// Dirs maps the other blocks of the window to a path or a file:// URL.
	Dirs map[string]string `json:"dirs"`
}

// Select picks the working block: the focused terminal in self's window,
// else prev if it is still a terminal there, else the first other terminal.
// Visible is true when self's window is the session's active window, no other
// block is zoomed over it, and a Rex app is attached. The app attaches to every
// session, so a pane in a session the app does not show still counts as visible.
func Select(v View, self, prev string) (working string, visible bool) {
	for _, w := range v.Windows {
		var terminals []string
		mine := false
		for _, l := range w.Layers {
			for _, b := range l.Blocks {
				if b.BlockID == self {
					mine = true
				} else if b.Flavor == terminal {
					terminals = append(terminals, b.BlockID)
				}
			}
		}
		if !mine {
			continue
		}
		has := func(id string) bool {
			for _, t := range terminals {
				if t == id {
					return true
				}
			}
			return false
		}
		switch {
		case has(w.FocusedBlockID):
			working = w.FocusedBlockID
		case has(prev):
			working = prev
		case len(terminals) > 0:
			working = terminals[0]
		}
		if w.WindowID == v.ActiveWindowID && (w.ZoomedBlockID == "" || w.ZoomedBlockID == self) {
			for _, c := range v.Clients {
				if c.Info.Kind == "app" {
					visible = true
				}
			}
		}
		return working, visible
	}
	return "", false
}

// decodePWD turns the file:// URL a terminal reports into a plain path.
func decodePWD(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "file" {
		return raw
	}
	return u.Path
}

// Resolver returns the last state that Follow received.
type Resolver struct {
	self   string
	stream func(ctx context.Context, emit func([]byte)) error
	ready  chan struct{} // closed at the first state or failure
	once   sync.Once
	mu     sync.Mutex
	source model.Source
	err    error
}

// NewResolver needs a running Follow; initial is the block that was focused
// when the pane opened.
func NewResolver(self, initial string) *Resolver {
	return &Resolver{
		self: self,
		stream: func(ctx context.Context, emit func([]byte)) error {
			return run(ctx, followScript, self, emit)
		},
		ready:  make(chan struct{}),
		source: model.Source{PaneID: initial},
	}
}

// Resolve blocks until Follow gets a first state or failure.
func (r *Resolver) Resolve(ctx context.Context) (model.Source, error) {
	select {
	case <-r.ready:
	case <-ctx.Done():
		return model.Source{}, ctx.Err()
	}
	r.mu.Lock()
	s, err := r.source, r.err
	r.mu.Unlock()
	if err != nil || s.EmptyReason != "" {
		return s, err
	}
	return glance.Checkout(ctx, s)
}

// update takes the state in line and reports whether line had one.
func (r *Resolver) update(line []byte) bool {
	var v View
	if err := json.Unmarshal(line, &v); err != nil {
		r.fail(fmt.Errorf("decode rex state: %w", err))
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	working, visible := Select(v, r.self, r.source.PaneID)
	r.source, r.err = model.Source{PaneID: working, Visible: visible, CWD: decodePWD(v.Dirs[working])}, nil
	if working == "" {
		r.source.EmptyReason = model.NoWorkingPane
	}
	r.once.Do(func() { close(r.ready) })
	return true
}

// fail makes Resolve report err until the next state. The pane keeps what it
// shows.
func (r *Resolver) fail(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = err
	r.once.Do(func() { close(r.ready) })
}
