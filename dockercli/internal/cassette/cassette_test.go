package cassette

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"
)

// Problems is what the suites fail on: a request no interaction answers,
// and a body other than the recorded one. A body that says the same thing
// in other words (another key order, an empty default spelt out) is none.
func TestProblemsAreUnansweredRequestsAndOtherBodies(t *testing.T) {
	s, err := Start(&Cassette{Name: "t", Interactions: []Interaction{
		{Method: "POST", Path: "/containers/create", RequestBody: json.RawMessage(`{"Image":"alpine","Env":["A=1"]}`),
			Status: 201, Body: json.RawMessage(`{"Id":"x"}`)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", s.Socket)
	}}}
	post := func(path, body string) int {
		resp, err := client.Post("http://docker/v1.47"+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := post("/containers/create", `{"Env":["A=1"],"Image":"alpine","Tty":false,"Labels":{}}`); code != 201 ||
		len(s.Problems()) != 0 {
		t.Fatalf("the same body in other words: %d %q", code, s.Problems())
	}
	post("/containers/create", `{"Image":"alpine","Env":["A=2"]}`)
	if code := post("/containers/prune", ""); code != http.StatusNotImplemented {
		t.Fatalf("an unrecorded request: %d", code)
	}
	got := s.Problems()
	if len(got) != 2 || !strings.HasPrefix(got[0], "unexpected request POST /v1.47/containers/prune") ||
		!strings.Contains(got[1], `body {"Env":["A=2"],"Image":"alpine"}, recorded {"Env":["A=1"],"Image":"alpine"}`) {
		t.Fatalf("%q", got)
	}
}
