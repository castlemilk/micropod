package compose

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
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
// pkg/kvfile, which docker compose uses for this format.
func parseRawEnv(r io.Reader, lookup func(string) (string, bool)) ([]string, error) {
	var lines []string
	scanner := bufio.NewScanner(r)
	for n := 1; scanner.Scan(); n++ {
		text := scanner.Bytes()
		if !utf8.Valid(text) {
			return nil, fmt.Errorf("invalid utf8 bytes at line %d: %v", n, text)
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
			return nil, fmt.Errorf("no variable name on line '%s'", line)
		}
		if strings.ContainsAny(key, " \t") {
			return nil, fmt.Errorf("variable '%s' contains whitespaces", key)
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
