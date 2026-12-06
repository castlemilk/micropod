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
	"reflect"
	"sort"
	"strings"
	"text/tabwriter"
	"text/template"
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
		"join":     join,
		"title":    strings.Title, //nolint:staticcheck // docker's title: strings.Title, ASCII only
		"lower":    strings.ToLower,
		"upper":    strings.ToUpper,
		"pad":      pad,
		"truncate": truncate,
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
		"truncate": func(v any, _ int) any { return v },
	}
}

func formatJSON(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return strings.TrimSpace(buf.String())
}

// pad is docker's: an empty value stays empty.
func pad(s string, prefix, suffix int) string {
	if s == "" {
		return s
	}
	return strings.Repeat(" ", prefix) + s + strings.Repeat(" ", suffix)
}

// truncate is docker's: by bytes.
func truncate(s string, n int) string {
	if len(s) < n {
		return s
	}
	return s[:n]
}

// join is docker's: any list or map (a map's values, sorted).
func join(elems any, sep string) (string, error) {
	if elems == nil {
		return "", nil
	}
	if ss, ok := elems.([]string); ok {
		return strings.Join(ss, sep), nil
	}
	switch rv := reflect.ValueOf(elems); rv.Kind() {
	case reflect.Array, reflect.Slice:
		var b strings.Builder
		for i := range rv.Len() {
			if i > 0 {
				b.WriteString(sep)
			}
			_, _ = fmt.Fprint(&b, rv.Index(i).Interface())
		}
		return b.String(), nil
	case reflect.Map:
		out := make([]string, 0, rv.Len())
		for _, k := range rv.MapKeys() {
			out = append(out, fmt.Sprint(rv.MapIndex(k).Interface()))
		}
		sort.Strings(out)
		return strings.Join(out, sep), nil
	default:
		return "", fmt.Errorf("expected slice, got %T", elems)
	}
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
	return WriteHeader(w, name, f, Header(header), rows)
}

// Header heads a table's columns: a field's header by its name, and for
// `{{.Label "com.example.x"}}` the label's last part, as docker heads them.
type Header map[string]string

// Label is a label column's header: the last dotted part, - and _ as
// spaces.
func (h Header) Label(name string) string {
	parts := strings.Split(name, ".")
	return strings.NewReplacer("-", " ", "_", " ").Replace(parts[len(parts)-1])
}

// WriteHeader is Write with a Header. Its errors are docker's list
// formatter's: "template parsing error: ..." (exit 1, unlike version's 64).
func WriteHeader(w io.Writer, name, f string, header Header, rows []any) error {
	text := Prepare(f)
	t, err := template.New(name).Funcs(Funcs()).Parse(text)
	if err != nil {
		return fmt.Errorf("template parsing error: %w", err)
	}
	if !IsTable(f) {
		var buf bytes.Buffer
		for _, row := range rows {
			if err := t.Execute(&buf, row); err != nil {
				return fmt.Errorf("template parsing error: %w", err)
			}
			buf.WriteByte('\n')
		}
		_, err := w.Write(buf.Bytes())
		return err
	}
	var body bytes.Buffer
	for _, row := range rows {
		if err := t.Execute(&body, row); err != nil {
			return fmt.Errorf("template parsing error: %w", err)
		}
		body.WriteByte('\n')
	}
	tw := tabwriter.NewWriter(w, 10, 1, 3, ' ', 0)
	ht, err := template.New(name).Funcs(Funcs()).Funcs(headerFuncs()).Parse(text)
	if err != nil {
		return fmt.Errorf("template parsing error: %w", err)
	}
	var head bytes.Buffer
	// docker writes what the header template wrote before any error.
	_ = ht.Execute(&head, header)
	_, _ = tw.Write(head.Bytes())
	_, _ = tw.Write([]byte("\n"))
	_, _ = tw.Write(body.Bytes())
	return tw.Flush()
}

// ExecuteList renders one value with a list command's custom template
// (json and the escapes as Write reads them), as is: no newline added.
// Errors are the list formatter's.
func ExecuteList(w io.Writer, f string, v any) error {
	t, err := template.New("").Funcs(Funcs()).Parse(Prepare(f))
	if err != nil {
		return fmt.Errorf("template parsing error: %w", err)
	}
	return t.Execute(w, v)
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

// MethodsJSON is what docker's `{{json .}}` prints for a row of a list: an
// object of every exported method that takes no argument and returns one
// value, by method name.
func MethodsJSON(v any) ([]byte, error) {
	val := reflect.ValueOf(v)
	typ := val.Type()
	m := map[string]any{}
	for i := 0; i < val.NumMethod(); i++ {
		method := typ.Method(i)
		fn := val.Method(i)
		if method.Name == "MarshalJSON" || method.Name == "FullHeader" || fn.Type().NumIn() != 0 ||
			fn.Type().NumOut() != 1 {
			continue
		}
		m[method.Name] = fn.Call(nil)[0].Interface()
	}
	return json.Marshal(m)
}
