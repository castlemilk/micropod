// Package format renders --format the way the docker CLI does: Go
// text/template with docker's functions, the `table` directive (a header
// row, columns aligned by a tab writer), and `json` (one JSON object per
// line).
package format

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"text/template"
	"unicode"
)

// Directives.
const (
	TableKey = "table"
	JSONKey  = "json"
	// JSONTemplate is what `--format json` means.
	JSONTemplate = "{{json .}}"
)

// Funcs are docker's template functions.
func Funcs() template.FuncMap {
	return template.FuncMap{
		"json":     formatJSON,
		"split":    strings.Split,
		"join":     strings.Join,
		"title":    title,
		"lower":    strings.ToLower,
		"upper":    strings.ToUpper,
		"pad":      pad,
		"truncate": truncate,
		"println":  fmt.Sprintln,
	}
}

// headerFuncs leave a header value as it is, so `{{json .Name}}` in a table
// heads its column NAME.
func headerFuncs() template.FuncMap {
	same := func(v any) any { return v }
	return template.FuncMap{
		"json":     same,
		"split":    func(v any, _ string) any { return v },
		"join":     func(v any, _ string) any { return v },
		"title":    same,
		"lower":    same,
		"upper":    same,
		"pad":      func(v any, _, _ int) any { return v },
		"truncate": func(v any, _ int) any { return v },
		"println":  func(v ...any) string { return fmt.Sprint(v...) },
	}
}

func formatJSON(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return strings.TrimSpace(buf.String())
}

func title(s string) string {
	prev := ' '
	return strings.Map(func(r rune) rune {
		up := unicode.IsSpace(prev) || prev == '-' || prev == '_'
		prev = r
		if up {
			return unicode.ToTitle(r)
		}
		return r
	}, s)
}

func pad(s string, prefix, suffix int) string {
	return strings.Repeat(" ", prefix) + s + strings.Repeat(" ", suffix)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// ParseError is a template that does not parse: docker exits 64.
type ParseError struct{ Err error }

func (e *ParseError) Error() string { return "template parsing error: " + e.Err.Error() }

// Parse parses a template with docker's functions.
func Parse(name, text string) (*template.Template, error) {
	t, err := template.New(name).Funcs(Funcs()).Parse(text)
	if err != nil {
		return nil, &ParseError{Err: err}
	}
	return t, nil
}

// IsTable reports the table directive.
func IsTable(f string) bool { return strings.HasPrefix(strings.TrimSpace(f), TableKey) }

// IsJSON reports `--format json`.
func IsJSON(f string) bool { return strings.TrimSpace(f) == JSONKey }

// Prepare is docker's preFormat: the table directive and `json` replaced,
// surrounding spaces trimmed, and the escapes \t and \n made real.
func Prepare(f string) string {
	out := strings.TrimSpace(f)
	switch {
	case IsTable(out):
		out = out[len(TableKey):]
	case IsJSON(out):
		out = JSONTemplate
	}
	out = strings.Trim(out, " ")
	return strings.NewReplacer(`\t`, "\t", `\n`, "\n").Replace(out)
}

// Write renders rows with format f: for a table, a header row (the
// template run over header, whose values head the columns) and aligned
// columns; otherwise one rendering per row. Each rendering ends with a
// newline.
func Write(w io.Writer, name, f string, header map[string]string, rows []any) error {
	text := Prepare(f)
	t, err := Parse(name, text)
	if err != nil {
		return err
	}
	if !IsTable(f) {
		var buf bytes.Buffer
		for _, row := range rows {
			if err := t.Execute(&buf, row); err != nil {
				return err
			}
			buf.WriteByte('\n')
		}
		_, err := w.Write(buf.Bytes())
		return err
	}
	var body bytes.Buffer
	for _, row := range rows {
		if err := t.Execute(&body, row); err != nil {
			return err
		}
		body.WriteByte('\n')
	}
	tw := tabwriter.NewWriter(w, 10, 1, 3, ' ', 0)
	ht, err := template.New(name).Funcs(headerFuncs()).Parse(text)
	if err != nil {
		return &ParseError{Err: err}
	}
	var head bytes.Buffer
	if err := ht.Execute(&head, header); err != nil {
		return err
	}
	if line := head.String(); strings.TrimSpace(line) != "" {
		_, _ = tw.Write(head.Bytes())
		_, _ = tw.Write([]byte("\n"))
	}
	_, _ = tw.Write(body.Bytes())
	return tw.Flush()
}

// Execute renders one value with a custom template, adding a newline.
func Execute(w io.Writer, name, f string, v any) error {
	t, err := Parse(name, Prepare(f))
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, v); err != nil {
		return err
	}
	buf.WriteByte('\n')
	_, err = w.Write(buf.Bytes())
	return err
}

// Indented is `docker inspect`'s output: a JSON array indented by four
// spaces.
func Indented(w io.Writer, v any) error {
	data, err := json.MarshalIndent(v, "", "    ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(data))
	return err
}
