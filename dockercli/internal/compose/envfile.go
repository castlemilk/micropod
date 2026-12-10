package compose

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/compose-spec/compose-go/v2/dotenv"
)

// docker compose registers the env_file format `raw` itself (its
// cmd/compose package): a file read as `docker run --env-file` reads one,
// values verbatim. compose-go knows only the default format, so without
// this a service with `env_file: [{path: …, format: raw}]` fails to load
// ("unsupported env_file format").
func init() {
	dotenv.RegisterFormat("raw", rawEnvFile)
}

func rawEnvFile(r io.Reader, filename string, vars map[string]string, lookup func(key string) (string, bool)) error {
	lines, err := parseRawEnv(r, lookup)
	if err != nil {
		return fmt.Errorf("failed to parse env_file %s: %w", filename, err)
	}
	for _, line := range lines {
		key, value, _ := strings.Cut(line, "=")
		vars[key] = value
	}
	return nil
}

// parseRawEnv reads `docker run --env-file` lines: KEY=VALUE with the value
// as written (quotes, $, backslashes and trailing whitespace kept), leading
// whitespace dropped, empty lines and lines starting with # skipped, and a
// bare KEY taken from lookup (left out when lookup has no value for it). A
// key may not contain whitespace. These are the rules of docker/cli's
// pkg/kvfile, which docker compose uses for this format. An error names
// the line number only: never the line, its bytes or its key, any of which
// may be a value (a secret) and would reach a CI log.
func parseRawEnv(r io.Reader, lookup func(string) (string, bool)) ([]string, error) {
	var lines []string
	scanner := bufio.NewScanner(r)
	for n := 1; scanner.Scan(); n++ {
		text := scanner.Bytes()
		if !utf8.Valid(text) {
			return nil, fmt.Errorf("line %d: invalid UTF-8", n)
		}
		if n == 1 {
			text = bytes.TrimPrefix(text, []byte{0xEF, 0xBB, 0xBF})
		}
		line := strings.TrimLeftFunc(string(text), unicode.IsSpace)
		if line == "" || line[0] == '#' {
			continue
		}
		key, _, hasValue := strings.Cut(line, "=")
		if key == "" {
			return nil, fmt.Errorf("line %d: no variable name", n)
		}
		if strings.ContainsAny(key, " \t") {
			return nil, fmt.Errorf("line %d: variable name contains whitespace", n)
		}
		if hasValue {
			lines = append(lines, line)
			continue
		}
		if lookup != nil {
			if value, ok := lookup(key); ok {
				lines = append(lines, key+"="+value)
			}
		}
	}
	return lines, scanner.Err()
}

// compose-go's errors for a malformed env file or .env quote what they
// failed on: the whole line, the rest of a line after an opening quote, or
// a value with a bad "${". Env files hold secrets, and these errors reach
// CI logs. Each quote is cut, leaving the file path, the line number (when
// compose-go gives one) and the offending character.
var envFileQuotes = []struct {
	pattern *regexp.Regexp
	keep    string
}{
	// dotenv: line N: unexpected character "!" in variable name "<the line>"
	{regexp.MustCompile(`(line \d+: unexpected character "(?:[^"\\]|\\.)*") in variable name "(?:[^"\\]|\\.)*"`), "${1} in a variable name"},
	// dotenv: line N: unterminated quoted value <the line from its quote>
	{regexp.MustCompile(`(line \d+: unterminated quoted value)[^\n]*`), "${1}"},
	// template: Invalid template: "<the value>"
	{regexp.MustCompile(`Invalid template: "(?:[^"\\]|\\.)*"`), "Invalid template"},
}

// withoutEnvFileText is err with compose-go's quotes of env-file text cut.
// It unwraps to err.
func withoutEnvFileText(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, q := range envFileQuotes {
		msg = q.pattern.ReplaceAllString(msg, q.keep)
	}
	if msg == err.Error() {
		return err
	}
	return &cutError{msg: msg, err: err}
}

type cutError struct {
	msg string
	err error
}

func (e *cutError) Error() string { return e.msg }
func (e *cutError) Unwrap() error { return e.err }
