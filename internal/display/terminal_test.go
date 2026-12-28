package display

import (
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
)

// screen is a terminal that knows the few sequences that a Display uses. Any other fails the test.
type screen struct {
	t *testing.T

	mutex  sync.Mutex
	width  int
	height int
	rows   []row // with those that have scrolled out of the window
	line   int   // of the cursor, in rows
	column int
}

// row is one row of the screen. A wide character has a second cell with 0.
type row struct {
	cells     []rune
	continues bool // the row before, whose text did not fit
}

func newScreen(t *testing.T, width int) *screen {
	return &screen{t: t, width: width, height: 24, rows: make([]row, 1)}
}

func (s *screen) size() (int, int) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	return s.width, s.height
}

var sequence = regexp.MustCompile(`^\x1b\[([AK])`)

func (s *screen) Write(data []byte) (int, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	for text := string(data); text != ""; {
		if found := sequence.FindStringSubmatch(text); found != nil {
			s.obey(found[1])
			text = text[len(found[0]):]

			continue
		}

		char := []rune(text)[0]
		text = text[len(string(char)):]

		switch {
		case char == '\r':
			s.column = 0
		case char == '\n':
			s.nextRow(false)
		case char < ' ':
			s.t.Errorf("the terminal got the control character %q", char)
		default:
			s.put(char)
		}
	}

	return len(data), nil
}

func (s *screen) obey(command string) {
	switch command {
	case "A":
		s.line = max(s.line-1, len(s.rows)-s.height, 0)
	case "K":
		s.rows[s.line] = row{cells: s.rows[s.line].cells[:min(s.column, len(s.rows[s.line].cells))]}
	}
}

func (s *screen) nextRow(continues bool) {
	s.line, s.column = s.line+1, 0
	if s.line == len(s.rows) {
		s.rows = append(s.rows, row{})
	}

	s.rows[s.line].continues = continues
}

func (s *screen) put(char rune) {
	cells := []rune{char, 0}[:charWidth(char)]
	if s.column+len(cells) > s.width {
		s.nextRow(true)
	}

	current := &s.rows[s.line]
	current.cells = append(current.cells[:s.column], cells...)
	s.column += len(cells)
}

// resize changes the window and wraps the text anew, as most terminals do.
func (s *screen) resize(width, height int) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	s.width, s.height = width, height

	old, cursor := s.rows, s.line
	s.rows = nil

	for i, r := range old {
		if !r.continues {
			s.rows = append(s.rows, row{})
			s.line, s.column = len(s.rows)-1, 0
		}

		for _, cell := range r.cells {
			if cell != 0 {
				s.put(cell)
			}
		}

		if i == cursor {
			cursor = s.line
			break // the cursor is always in the last row
		}
	}

	s.line = cursor
}

// text returns everything that was not erased, also what has scrolled away, without the empty rows at the end.
func (s *screen) text() string {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	var lines []string

	for _, r := range s.rows {
		text := string(slices.DeleteFunc(slices.Clone(r.cells), func(cell rune) bool { return cell == 0 }))
		if r.continues {
			lines[len(lines)-1] += text
		} else {
			lines = append(lines, text)
		}
	}

	return strings.TrimRight(strings.Join(lines, "\n"), "\n") + "\n"
}
