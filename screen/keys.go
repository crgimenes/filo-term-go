package screen

import "unicode/utf8"

// Key is a rune, or one of the synthetic codes below with modifiers or-ed
// in. The codes are filo-term's (src/keys.h): one vocabulary for the C host,
// the Filo programs and this package.
type Key rune

const (
	KeyUp      Key = 0xE000
	KeyDown    Key = 0xE001
	KeyRight   Key = 0xE002
	KeyLeft    Key = 0xE003
	KeyPgUp    Key = 0xE004
	KeyPgDn    Key = 0xE005
	KeyHome    Key = 0xE006
	KeyEnd     Key = 0xE007
	KeyDel     Key = 0xE008
	KeyIns     Key = 0xE009
	KeyBackTab Key = 0xE00B // Shift+Tab; not in keys.h, which has no use for it yet
	KeyEsc     Key = 0xE00F
	KeyF1      Key = 0xE080 // F1 to F12 are KeyF1 + 0 to 11

	ModShift Key = 0x10
	ModAlt   Key = 0x20
	ModCtrl  Key = 0x40

	KeyTab       Key = 9
	KeyEnter     Key = 13
	KeyBackspace Key = 127
)

// Ctrl is the key a control chord sends: Ctrl('w') is 23.
func Ctrl(r rune) Key {
	return Key(r & 0x1f)
}

// IsCode says k is a synthetic key and not a rune: the codes live in the
// first 256 of the private use area.
func (k Key) IsCode() bool {
	return k >= 0xE000 && k <= 0xE0FF
}

func (k Key) Base() Key {
	if !k.IsCode() {
		return k
	}
	return k &^ 0x70
}

// Printable says k is text to insert, not a key to obey.
func (k Key) Printable() bool {
	return !k.IsCode() && k >= ' ' && k != 0x7f
}

// Mouse is a pointer event from a terminal asked to report them
// (Terminal.Mouse). X and Y are cells from 0.
type Mouse struct {
	X, Y   int
	Button int // 0 left, 1 middle, 2 right; -1 when the terminal does not say (an X10 release)
	Action MouseAction
	Mods   Key // ModShift, ModAlt, ModCtrl
}

type MouseAction int

const (
	MousePress MouseAction = iota
	MouseRelease
	MouseDrag
	MouseWheelUp
	MouseWheelDown
	MouseWheelLeft // a trackpad swiped sideways, or a tilted wheel
	MouseWheelRight
)

// Paste marks the keys between PasteBegin and PasteEnd as pasted, not
// typed: an Enter among them is a newline, not a command.
type Paste int8

const (
	PasteNone Paste = iota
	PasteBegin
	PasteEnd
)

const csiMax = 32

// Decoder turns terminal bytes into keys. A lone ESC is ambiguous until the
// next byte, or the lack of one, says it was the key: the host calls Flush
// when the line has been quiet. Mouse reports go to OnMouse and paste
// marks to OnPaste; with none set they are swallowed like any unknown
// sequence.
type Decoder struct {
	OnMouse func(Mouse)
	OnPaste func(Paste)

	state int // 0 ground, 1 after ESC, 2 in CSI/SS3, 3 in a string, 4 ESC inside it, 5 in an X10 mouse report
	ss3   bool
	csi   []byte
	utf   []byte
}

func (d *Decoder) Pending() bool {
	return d.state != 0 || len(d.utf) > 0
}

// Flush ends whatever the quiet line left open: a lone ESC is the key, a
// half sequence is dropped.
func (d *Decoder) Flush(emit func(Key)) {
	if d.state == 1 {
		emit(KeyEsc)
	}
	d.state = 0
	d.utf = d.utf[:0]
}

func (d *Decoder) Feed(b byte, emit func(Key)) {
	switch d.state {
	case 1:
		switch b {
		case '[', 'O':
			d.state, d.ss3, d.csi = 2, b == 'O', d.csi[:0]
			return
		case ']', 'P', 'X', '^', '_':
			// OSC/DCS/SOS/PM/APC on input is a terminal answering a query
			// nobody here made: swallowed.
			d.state = 3
			return
		}
		d.state = 0
		emit(KeyEsc)
		// b goes on as ordinary input: Alt+x arrives as ESC, x
	case 2:
		d.csiByte(b, emit)
		return
	case 3:
		switch b {
		case 0x07:
			d.state = 0
		case 0x1b:
			d.state = 4
		}
		return
	case 4:
		d.state = 3
		if b == '\\' {
			d.state = 0
		}
		return
	case 5:
		d.csi = append(d.csi, b)
		if len(d.csi) < 3 {
			return
		}
		d.state = 0
		d.mouse(int(d.csi[0])-32, int(d.csi[1])-33, int(d.csi[2])-33, false, true)
		return
	}
	if b == 0x1b {
		d.state = 1
		d.utf = d.utf[:0]
		return
	}
	d.rune(b, emit)
}

func (d *Decoder) rune(b byte, emit func(Key)) {
	if len(d.utf) == 0 && b < utf8.RuneSelf {
		emit(Key(b))
		return
	}
	d.utf = append(d.utf, b)
	if !utf8.FullRune(d.utf) {
		return
	}
	r, size := utf8.DecodeRune(d.utf)
	if r == utf8.RuneError && size <= 1 {
		// invalid: drop the first byte and try the rest again
		rest := append([]byte(nil), d.utf[1:]...)
		d.utf = d.utf[:0]
		for _, c := range rest {
			d.rune(c, emit)
		}
		return
	}
	d.utf = d.utf[:0]
	emit(Key(r))
}

// csiByte takes one byte inside a CSI or SS3 sequence.
func (d *Decoder) csiByte(b byte, emit func(Key)) {
	if b == 0x1b { // a sequence cut short by the next one: start over
		d.state = 1
		return
	}
	if !d.ss3 && b == 'M' && len(d.csi) == 0 {
		d.state = 5 // X10: three raw bytes follow, button, column, row
		return
	}
	if !d.ss3 && (b == 'M' || b == 'm') && len(d.csi) > 0 && d.csi[0] == '<' {
		d.state = 0
		d.sgrMouse(d.csi[1:], b == 'm')
		return
	}
	if d.ss3 || (b >= 0x40 && b <= 0x7e) {
		d.state = 0
		if !d.ss3 && b == '~' && d.pasteMark() {
			return
		}
		k := csiKey(d.csi, b)
		if k != 0 {
			emit(k) // unknown sequences are swallowed
		}
		return
	}
	if len(d.csi) < csiMax {
		d.csi = append(d.csi, b)
	}
}

// pasteMark reads CSI 200~ and 201~, the brackets of a paste (keyin.c
// paste_mark); false when the sequence was another one.
func (d *Decoder) pasteMark() bool {
	if len(d.csi) != 3 || d.csi[0] != '2' || d.csi[1] != '0' {
		return false
	}
	p := PasteBegin
	switch d.csi[2] {
	case '0':
	case '1':
		p = PasteEnd
	default:
		return false
	}
	if d.OnPaste != nil {
		d.OnPaste(p)
	}
	return true
}

// sgrMouse reads "b;x;y" of an SGR report (ESC [ < b;x;y M, m on release).
func (d *Decoder) sgrMouse(params []byte, release bool) {
	var p [3]int
	np := 0
	for _, c := range params {
		if c == ';' {
			np++
			if np > 2 {
				return
			}
			continue
		}
		if c < '0' || c > '9' || p[np] > 99999 {
			return
		}
		p[np] = p[np]*10 + int(c-'0')
	}
	if np != 2 || p[1] < 1 || p[2] < 1 {
		return
	}
	d.mouse(p[0], p[1]-1, p[2]-1, release, false)
}

// mouse decodes the button byte the two encodings share: the low two bits
// are the button (3 is a release in X10), 4, 8 and 16 are shift, alt and
// ctrl, 32 is motion, 64 is the wheel (the button then says up, down,
// left, right).
func (d *Decoder) mouse(cb, x, y int, release, x10 bool) {
	if d.OnMouse == nil || cb < 0 || x < 0 || y < 0 {
		return
	}
	m := Mouse{X: x, Y: y, Button: cb & 3, Action: MousePress}
	if cb&4 != 0 {
		m.Mods |= ModShift
	}
	if cb&8 != 0 {
		m.Mods |= ModAlt
	}
	if cb&16 != 0 {
		m.Mods |= ModCtrl
	}
	switch {
	case cb&64 != 0:
		m.Action = MouseWheelUp + MouseAction(cb&3)
		m.Button = -1
	case cb&32 != 0:
		m.Action = MouseDrag
	case release:
		m.Action = MouseRelease
	case x10 && m.Button == 3:
		m.Action = MouseRelease
		m.Button = -1
	}
	d.OnMouse(m)
}

// csiKey maps a finished CSI/SS3 sequence to a key; 0 is none. Parameters
// are "n" or "n;mod", mod being 1 + the modifier bits (shift 1, alt 2, ctrl 4).
func csiKey(params []byte, final byte) Key {
	var p [2]int
	np := 0
	for _, c := range params {
		if c == ';' {
			np++
			if np > 1 {
				break
			}
			continue
		}
		if c < '0' || c > '9' {
			return 0
		}
		if p[np] > 9999 {
			return 0 // no key has a number that long; an overflow could alias one
		}
		p[np] = p[np]*10 + int(c-'0')
	}
	var mods Key
	if np >= 1 && p[1] >= 2 && p[1] <= 8 {
		mods = Key(p[1]-1) << 4 // #nosec G115 -- bounded to 1..7 by the test above
	}
	k := finalKey(final, p[0])
	if k == 0 {
		return 0
	}
	return k | mods
}

var fkeys = [14]Key{1, 2, 3, 4, 5, 0, 6, 7, 8, 9, 10, 0, 11, 12} // CSI 11~ to 24~

func finalKey(final byte, n int) Key {
	switch final {
	case 'A':
		return KeyUp
	case 'B':
		return KeyDown
	case 'C':
		return KeyRight
	case 'D':
		return KeyLeft
	case 'H':
		return KeyHome
	case 'F':
		return KeyEnd
	case 'Z':
		return KeyBackTab
	case 'P', 'Q', 'R', 'S':
		return KeyF1 + Key(final-'P')
	case '~':
		return tildeKey(n)
	}
	return 0
}

func tildeKey(n int) Key {
	switch n {
	case 1, 7:
		return KeyHome
	case 2:
		return KeyIns
	case 3:
		return KeyDel
	case 4, 8:
		return KeyEnd
	case 5:
		return KeyPgUp
	case 6:
		return KeyPgDn
	}
	if n >= 11 && n <= 24 && fkeys[n-11] != 0 {
		return KeyF1 + fkeys[n-11] - 1
	}
	return 0
}
