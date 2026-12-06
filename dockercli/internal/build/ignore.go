package build

import (
	"errors"
	"os"

	"github.com/moby/patternmatcher/ignorefile"
)

// Ignore is a .dockerignore's patterns, as BuildKit's file sync reads them;
// none when the file does not exist.
func Ignore(path string) ([]string, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return ignorefile.ReadAll(f)
}
