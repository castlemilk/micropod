package format

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

type row struct {
	Name    string
	Current bool
	Labels  map[string]string
	List    []string
}

func render(t *testing.T, f string, v any) string {
	t.Helper()
	var b bytes.Buffer
	if err := Execute(&b, "", f, v); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestDockersTemplateFunctions(t *testing.T) {
	v := row{Name: "<web> & co", Labels: map[string]string{"a": "1"}, List: []string{"x", "y"}}
	for f, want := range map[string]string{
		`{{json .Name}}`:               `"<web> & co"`, // no HTML escaping, as docker
		`{{json .Labels}}`:             `{"a":"1"}`,
		`{{join .List ","}}`:           "x,y",
		`{{split "a:b" ":"}}`:          "[a b]",
		`{{upper .Name}}`:              "<WEB> & CO",
		`{{lower "ABC"}}`:              "abc",
		`{{title "hello world-x"}}`:    "Hello World-X",
		`{{pad "x" 1 2}}`:              " x  ",
		`{{truncate "abcdef" 3}}`:      "abc",
		`{{println "a"}}`:              "a\n",
		`{{index .Labels "a"}}`:        "1",
		`{{range .List}}{{.}};{{end}}`: "x;y;",
	} {
		if got := render(t, f, v); got != want+"\n" {
			t.Errorf("%s: %q, want %q", f, got, want)
		}
	}
}

func TestParseErrorsAreDockersExit64Kind(t *testing.T) {
	_, err := Parse("version", "{{")
	var pe *ParseError
	if !errors.As(err, &pe) || err.Error() != "template parsing error: template: version:1: unclosed action" {
		t.Fatal(err)
	}
}

func TestPrepare(t *testing.T) {
	for in, want := range map[string]string{
		"table {{.Name}}\\t{{.Current}}": "{{.Name}}\t{{.Current}}",
		"json":                           JSONTemplate,
		"  {{.Name}}\\n ":                "{{.Name}}\n",
		"table":                          "",
	} {
		if got := Prepare(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	if !IsTable(" table {{.X}}") || IsTable("{{.X}} table") || !IsJSON(" json ") || IsJSON("{{json .}}") {
		t.Fatal("directives")
	}
}

// A table's header row runs the template over the header names, with
// docker's header functions passing names through; columns are padded as
// docker pads them (minimum width 10, 3 spaces between).
func TestTables(t *testing.T) {
	rows := []any{row{Name: "default", Current: true}, row{Name: "a-much-longer-name"}}
	header := map[string]string{"Name": "NAME"}
	var b bytes.Buffer
	if err := Write(&b, "", `table {{json .Name}}{{if .Current}} *{{end}}\t{{.Current}}`, header, rows); err != nil {
		t.Fatal(err)
	}
	// A field the header does not name heads its column "<no value>", as
	// in docker.
	want := "NAME                   <no value>\n" +
		"\"default\" *            true\n" +
		"\"a-much-longer-name\"   false\n"
	if b.String() != want {
		t.Fatalf("got\n%q\nwant\n%q", b.String(), want)
	}
	b.Reset()
	if err := Write(&b, "", "{{.Name}}", header, rows); err != nil {
		t.Fatal(err)
	}
	if b.String() != "default\na-much-longer-name\n" {
		t.Fatalf("%q", b.String())
	}
	b.Reset()
	if err := Write(&b, "", "table {{.Name}}", header, nil); err != nil || b.String() != "NAME\n" {
		t.Fatalf("an empty table is its header: %q %v", b.String(), err)
	}
	if err := Write(&b, "", "{{.Bogus}}", header, rows); err == nil || !strings.Contains(err.Error(), "can't evaluate field Bogus") {
		t.Fatalf("an execution error is returned: %v", err)
	}
}

func TestIndented(t *testing.T) {
	var b bytes.Buffer
	if err := Indented(&b, []any{map[string]string{"Path": "<IN MEMORY>"}}); err != nil {
		t.Fatal(err)
	}
	want := "[\n    {\n        \"Path\": \"\\u003cIN MEMORY\\u003e\"\n    }\n]\n"
	if b.String() != want {
		t.Fatalf("%q", b.String())
	}
}
