package screen

import (
	"errors"
	"os"
	"sync"
	"time"

	"golang.org/x/term"
)

// Event is a key, a mouse report (Mouse set, Key 0), a paste mark (Paste
// set, Key 0), or Resize with no key when the window changed size.
type Event struct {
	Key    Key
	Resize bool
	Mouse  *Mouse
	Paste  Paste
}

// How long the line stays quiet before a lone ESC counts as the key. Long
// enough for an arrow's bytes to arrive apart over ssh.
const quiet = 50 * time.Millisecond

// Terminal owns the controlling terminal while a program runs: raw mode,
// the alternate screen, autowrap off, the keys as events.
type Terminal struct {
	in     *os.File
	out    *os.File
	old    *term.State
	r      *Renderer
	events chan Event
	done   chan struct{}

	mu     sync.Mutex // the reader holds it across one wait and one read
	paused bool
	closed bool
	mouse  bool
	paste  bool

	sizeMu sync.Mutex // apart from mu, so Size never waits out a read
	w, h   int
}

var (
	ErrNotTerminal = errors.New("not a terminal")
	ErrClosed      = errors.New("terminal closed")
)

func Open() (*Terminal, error) {
	t := &Terminal{
		in:     os.Stdin,
		out:    os.Stdout,
		events: make(chan Event, 64),
		done:   make(chan struct{}),
	}
	if !term.IsTerminal(int(t.in.Fd())) || !term.IsTerminal(int(t.out.Fd())) {
		return nil, ErrNotTerminal
	}
	err := checkFd(int(t.in.Fd()))
	if err != nil {
		return nil, err
	}
	t.r = NewRenderer(t.out)
	err = t.enter()
	if err != nil {
		return nil, err
	}
	t.w, t.h = t.size()
	go t.loop()
	return t, nil
}

func (t *Terminal) enter() error {
	old, err := term.MakeRaw(int(t.in.Fd()))
	if err != nil {
		return err
	}
	t.old = old
	_, err = t.out.WriteString("\x1b[?1049h\x1b[?7l\x1b[?25l" + t.mouseMode() + t.pasteMode())
	if err != nil {
		return errors.Join(err, t.leave()) // never hand back a terminal left raw
	}
	t.r.Invalidate()
	return nil
}

func (t *Terminal) leave() error {
	off := ""
	if t.mouse {
		off = mouseOff
	}
	if t.paste {
		off += pasteOff
	}
	_, err := t.out.WriteString(off + "\x1b[0m\x1b[?25h\x1b[?7h\x1b[?1049l")
	if t.old != nil {
		err = errors.Join(err, term.Restore(int(t.in.Fd()), t.old))
	}
	return err
}

// Close gives the terminal back as it was found. It is safe to call more
// than once, and from another goroutine (a signal handler).
func (t *Terminal) Close() error {
	t.mu.Lock() // the reader is between reads, and will not read again
	defer t.mu.Unlock()
	if t.closed {
		return nil
	}
	t.closed = true
	close(t.done)
	if t.paused {
		return nil // Suspend already gave it back
	}
	return t.leave()
}

// Suspend hands the terminal to another program (an editor, a pager) until
// Resume; no key is read meanwhile, so none is stolen from it.
func (t *Terminal) Suspend() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return ErrClosed
	}
	if t.paused {
		return nil
	}
	t.paused = true
	return t.leave()
}

// Resume takes the terminal back; the next Draw repaints everything.
func (t *Terminal) Resume() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return ErrClosed
	}
	if !t.paused {
		return nil
	}
	err := t.enter()
	if err != nil {
		return err // still paused: nothing was taken back
	}
	t.paused = false
	return nil
}

// Clicks, drags (1002) and the wheel, reported as SGR (1006) where the
// terminal knows it; the rest fall back to X10, which the Decoder also reads.
const (
	mouseOn  = "\x1b[?1000h\x1b[?1002h\x1b[?1006h"
	mouseOff = "\x1b[?1006l\x1b[?1002l\x1b[?1000l"
)

func (t *Terminal) mouseMode() string {
	if t.mouse {
		return mouseOn
	}
	return ""
}

// Mouse asks the terminal to report the mouse as events, or to stop. While
// it reports, selecting text takes a modifier (Fn in Terminal.app,
// Shift in most others). Suspend gives the mouse back with the terminal and
// Resume takes it again.
func (t *Terminal) Mouse(on bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return ErrClosed
	}
	if t.mouse == on {
		return nil
	}
	t.mouse = on
	if t.paused {
		return nil
	}
	seq := mouseOff
	if on {
		seq = mouseOn
	}
	_, err := t.out.WriteString(seq)
	return err
}

const (
	pasteOn  = "\x1b[?2004h"
	pasteOff = "\x1b[?2004l"
)

func (t *Terminal) pasteMode() string {
	if t.paste {
		return pasteOn
	}
	return ""
}

// Paste asks the terminal to bracket pastes, which then arrive as keys
// between a PasteBegin and a PasteEnd event, or to stop. Off, a pasted
// newline is an Enter like any other. Suspend and Resume carry it as they
// do the mouse.
func (t *Terminal) Paste(on bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return ErrClosed
	}
	if t.paste == on {
		return nil
	}
	t.paste = on
	if t.paused {
		return nil
	}
	seq := pasteOff
	if on {
		seq = pasteOn
	}
	_, err := t.out.WriteString(seq)
	return err
}

// Events closes when the terminal is gone (EOF, a hangup).
func (t *Terminal) Events() <-chan Event {
	return t.events
}

func (t *Terminal) Size() (w, h int) {
	t.sizeMu.Lock()
	defer t.sizeMu.Unlock()
	return t.w, t.h
}

func (t *Terminal) Draw(c *Canvas) error {
	return t.r.Draw(c)
}

func (t *Terminal) size() (w, h int) {
	w, h, err := term.GetSize(int(t.out.Fd()))
	if err != nil {
		return 80, 24
	}
	return w, h
}

func (t *Terminal) loop() {
	defer close(t.events)
	var evs []Event
	d := Decoder{
		OnMouse: func(m Mouse) { evs = append(evs, Event{Mouse: &m}) },
		OnPaste: func(p Paste) { evs = append(evs, Event{Paste: p}) },
	}
	collect := func(k Key) { evs = append(evs, Event{Key: k}) }
	buf := make([]byte, 256)
	for {
		select {
		case <-t.done:
			return
		default:
		}
		t.mu.Lock()
		if t.closed {
			t.mu.Unlock()
			return
		}
		if t.paused {
			t.mu.Unlock()
			time.Sleep(quiet)
			continue
		}
		n, err := readQuiet(t.in, buf, quiet)
		t.mu.Unlock()
		if err != nil {
			return
		}
		w, h := t.size()
		t.sizeMu.Lock()
		resized := w != t.w || h != t.h
		t.w, t.h = w, h
		t.sizeMu.Unlock()

		evs = evs[:0]
		for _, b := range buf[:n] {
			d.Feed(b, collect)
		}
		if n == 0 && d.Pending() {
			d.Flush(collect)
		}
		if resized {
			evs = append(evs, Event{Resize: true})
		}
		for _, ev := range evs {
			select {
			case t.events <- ev:
			case <-t.done:
				return
			}
		}
	}
}
