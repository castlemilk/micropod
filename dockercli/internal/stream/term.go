package stream

import (
	"io"
	"os"

	"golang.org/x/term"
)

// IsTerminal reports a stream that is a terminal.
func IsTerminal(f any) bool {
	file, ok := f.(*os.File)
	return ok && term.IsTerminal(int(file.Fd()))
}

// Size is a terminal's rows and columns; 0, 0 when it is none.
func Size(f any) (rows, cols int) {
	file, ok := f.(*os.File)
	if !ok {
		return 0, 0
	}
	w, h, err := term.GetSize(int(file.Fd()))
	if err != nil {
		return 0, 0
	}
	return h, w
}

// Raw puts a terminal in raw mode and returns how to restore it.
func Raw(f any) (restore func(), err error) {
	file, ok := f.(*os.File)
	if !ok || !term.IsTerminal(int(file.Fd())) {
		return func() {}, nil
	}
	state, err := term.MakeRaw(int(file.Fd()))
	if err != nil {
		return func() {}, err
	}
	return func() { _ = term.Restore(int(file.Fd()), state) }, nil
}

// Width is a writer's terminal width, else 0.
func Width(w io.Writer) int {
	_, cols := Size(w)
	return cols
}
