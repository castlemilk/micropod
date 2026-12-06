package format

import (
	"bytes"
	"testing"
)

func TestDecodedObjectsKeepTheEnginesOrder(t *testing.T) {
	raw := []byte(`{"Id":"x","Config":{"Zeta":1,"Alpha":"<a>","Labels":{"b":"2","a":"1"}},"Size":12}`)
	var out bytes.Buffer
	if err := ExecuteRaw(&out, `{{json .Config}} {{.Size}} {{index .Config.Labels "a"}}`, raw); err != nil {
		t.Fatal(err)
	}
	if want := `{"Zeta":1,"Alpha":"<a>","Labels":{"b":"2","a":"1"}} 12 1` + "\n"; out.String() != want {
		t.Fatalf("%q", out.String())
	}
	if err := ExecuteRaw(&out, "{{.Nope}}", raw); err == nil {
		t.Fatal("a missing key is an error, as in docker's raw fallback")
	}
}

func TestDockersHelperFunctions(t *testing.T) {
	var out bytes.Buffer
	v := map[string]any{"L": []any{"a", "b"}, "E": "", "S": "abcdef"}
	if err := Execute(&out, "", `{{join .L ","}}|{{pad .E 1 1}}|{{pad .S 1 0}}|{{truncate .S 3}}|{{title "a_b c"}}`, v); err != nil {
		t.Fatal(err)
	}
	if want := "a,b|| abcdef|abc|A_b C\n"; out.String() != want {
		t.Fatalf("%q", out.String())
	}
}
