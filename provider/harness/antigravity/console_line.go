package antigravity

import (
	"bufio"
	"io"
	"unicode"
	"unicode/utf8"
)

// keyKind classifies one decoded keystroke from the console's input stream.
type keyKind int

const (
	keyRune keyKind = iota
	keySubmit
	keyCtrlC
	keyCtrlD
	keyEOF
	keyBackspace
	keyDelete
	keyLeft
	keyRight
	keyHome
	keyEnd
	keyClearBefore
	keyClearAfter
	keyDeleteWord
)

// keyEvent is one decoded keystroke or EOF signal.
type keyEvent struct {
	kind keyKind
	r    rune
}

// lineEditor holds the editable input line for the console's prompt.
type lineEditor struct {
	buf    []rune
	cursor int
}

// apply processes one editing keyEvent and reports whether the line buffer
// changed. Submit, Ctrl-C, Ctrl-D and EOF are handled by the caller.
func (e *lineEditor) apply(ev keyEvent) bool {
	switch ev.kind {
	case keyRune:
		if ev.r < 0x20 || ev.r == 0x7f {
			return false
		}
		e.buf = append(e.buf, 0)
		copy(e.buf[e.cursor+1:], e.buf[e.cursor:])
		e.buf[e.cursor] = ev.r
		e.cursor++
		return true
	case keyBackspace:
		if e.cursor == 0 {
			return false
		}
		copy(e.buf[e.cursor-1:], e.buf[e.cursor:])
		e.buf = e.buf[:len(e.buf)-1]
		e.cursor--
		return true
	case keyDelete:
		if e.cursor >= len(e.buf) {
			return false
		}
		copy(e.buf[e.cursor:], e.buf[e.cursor+1:])
		e.buf = e.buf[:len(e.buf)-1]
		return true
	case keyLeft:
		if e.cursor == 0 {
			return false
		}
		e.cursor--
		return true
	case keyRight:
		if e.cursor >= len(e.buf) {
			return false
		}
		e.cursor++
		return true
	case keyHome:
		if e.cursor == 0 {
			return false
		}
		e.cursor = 0
		return true
	case keyEnd:
		if e.cursor == len(e.buf) {
			return false
		}
		e.cursor = len(e.buf)
		return true
	case keyClearBefore:
		if e.cursor == 0 {
			return false
		}
		e.buf = append(e.buf[:0], e.buf[e.cursor:]...)
		e.cursor = 0
		return true
	case keyClearAfter:
		if e.cursor >= len(e.buf) {
			return false
		}
		e.buf = e.buf[:e.cursor]
		return true
	case keyDeleteWord:
		if e.cursor == 0 {
			return false
		}
		pos := e.cursor
		for pos > 0 && unicode.IsSpace(e.buf[pos-1]) {
			pos--
		}
		for pos > 0 && !unicode.IsSpace(e.buf[pos-1]) {
			pos--
		}
		copy(e.buf[pos:], e.buf[e.cursor:])
		e.buf = e.buf[:len(e.buf)-(e.cursor-pos)]
		e.cursor = pos
		return true
	default:
		return false
	}
}

// Composing reports whether the person has typed text that has not yet been
// submitted or cleared.
func (e *lineEditor) Composing() bool { return len(e.buf) > 0 }

// Text returns the current buffer as a string.
func (e *lineEditor) Text() string { return string(e.buf) }

// Cursor returns the rune offset of the cursor.
func (e *lineEditor) Cursor() int { return e.cursor }

// Take returns the current buffer text and resets the editor to empty.
func (e *lineEditor) Take() string {
	s := string(e.buf)
	e.Clear()
	return s
}

// Clear resets the line buffer to empty.
func (e *lineEditor) Clear() {
	e.buf = e.buf[:0]
	e.cursor = 0
}

// readKeys decodes raw terminal bytes from r into keyEvents on out until
// EOF or read error, emitting a final keyEOF before closing out.
func readKeys(r io.Reader, out chan<- keyEvent) {
	defer close(out)
	br := bufio.NewReaderSize(r, 256)
	lastCR := false
	for {
		b, err := br.ReadByte()
		if err != nil {
			out <- keyEvent{kind: keyEOF}
			return
		}
		if b == '\n' && lastCR {
			lastCR = false
			continue
		}
		lastCR = false
		switch b {
		case '\r':
			lastCR = true
			out <- keyEvent{kind: keySubmit}
		case '\n':
			out <- keyEvent{kind: keySubmit}
		case 0x03: // Ctrl-C
			out <- keyEvent{kind: keyCtrlC}
		case 0x04: // Ctrl-D
			out <- keyEvent{kind: keyCtrlD}
		case 0x7f, 0x08: // Backspace / DEL
			out <- keyEvent{kind: keyBackspace}
		case 0x01: // Ctrl-A
			out <- keyEvent{kind: keyHome}
		case 0x05: // Ctrl-E
			out <- keyEvent{kind: keyEnd}
		case 0x0b: // Ctrl-K
			out <- keyEvent{kind: keyClearAfter}
		case 0x15: // Ctrl-U
			out <- keyEvent{kind: keyClearBefore}
		case 0x17: // Ctrl-W
			out <- keyEvent{kind: keyDeleteWord}
		case 0x1b: // ESC
			if ev, ok := readEscapeSequence(br); ok {
				out <- ev
			}
		default:
			if b < 0x20 {
				continue
			}
			if b < utf8.RuneSelf {
				out <- keyEvent{kind: keyRune, r: rune(b)}
				continue
			}
			if err := br.UnreadByte(); err != nil {
				continue
			}
			rn, _, err := br.ReadRune()
			if err != nil {
				out <- keyEvent{kind: keyEOF}
				return
			}
			if rn != utf8.RuneError {
				out <- keyEvent{kind: keyRune, r: rn}
			}
		}
	}
}

// readEscapeSequence decodes common CSI/SS3 navigation sequences after ESC.
// Unknown sequences are consumed cleanly and ignored.
func readEscapeSequence(br *bufio.Reader) (keyEvent, bool) {
	next, err := br.ReadByte()
	if err != nil {
		return keyEvent{}, false
	}
	if next == 'O' {
		final, err := br.ReadByte()
		if err != nil {
			return keyEvent{}, false
		}
		switch final {
		case 'H':
			return keyEvent{kind: keyHome}, true
		case 'F':
			return keyEvent{kind: keyEnd}, true
		case 'C':
			return keyEvent{kind: keyRight}, true
		case 'D':
			return keyEvent{kind: keyLeft}, true
		default:
			return keyEvent{}, false
		}
	}
	if next != '[' {
		return keyEvent{}, false
	}
	var params [16]byte
	n := 0
	for {
		b, err := br.ReadByte()
		if err != nil {
			return keyEvent{}, false
		}
		if b >= 0x40 && b <= 0x7e {
			switch b {
			case 'C':
				return keyEvent{kind: keyRight}, true
			case 'D':
				return keyEvent{kind: keyLeft}, true
			case 'H':
				return keyEvent{kind: keyHome}, true
			case 'F':
				return keyEvent{kind: keyEnd}, true
			case '~':
				p := string(params[:n])
				switch p {
				case "1", "7":
					return keyEvent{kind: keyHome}, true
				case "3":
					return keyEvent{kind: keyDelete}, true
				case "4", "8":
					return keyEvent{kind: keyEnd}, true
				}
			}
			return keyEvent{}, false
		}
		if n < len(params) {
			params[n] = b
			n++
		}
	}
}
