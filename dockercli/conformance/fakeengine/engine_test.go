package fakeengine

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"
)

// An ID prefix two containers share is the engine's error, not "No such
// container": the Micropod engine's 409 (guest/runner dockerEngine.lookup),
// dockerd's 400 under Moby (moby container/view.go).
func TestAnAmbiguousContainerIDPrefixIsTheEnginesError(t *testing.T) {
	for _, tc := range []struct {
		moby   bool
		status int
		msg    string
	}{
		{false, http.StatusConflict, "ambiguous container ID"},
		{true, http.StatusBadRequest, "multiple IDs found with provided prefix: abcd"},
	} {
		e, err := StartWith(tc.moby)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(e.Close)
		e.mu.Lock()
		for i, name := range []string{"one", "two"} {
			e.containers = append(e.containers, e.newContainer("abcd"+ID("ambiguous", i)[4:], name, e.images[0],
				[]string{"true"}, false, false, nil, Epoch))
		}
		e.mu.Unlock()
		client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", e.Socket)
		}}}
		for _, ref := range []struct {
			ref    string
			status int
			msg    string
		}{
			{"abcd", tc.status, tc.msg},
			{"abcd" + ID("ambiguous", 0)[4:12], http.StatusOK, ""},
			{"one", http.StatusOK, ""},
			{"ffffffff", http.StatusNotFound, "No such container: ffffffff"},
		} {
			for _, path := range []string{"/v1.47/containers/" + ref.ref + "/json", "/v1.47/commit?container=" + ref.ref} {
				method := http.MethodGet
				if strings.Contains(path, "commit") {
					method = http.MethodPost
				}
				req, _ := http.NewRequest(method, "http://docker"+path, nil)
				resp, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				var body struct{ Message string }
				_ = json.NewDecoder(resp.Body).Decode(&body)
				resp.Body.Close()
				if resp.StatusCode != ref.status && !(ref.status == http.StatusOK && resp.StatusCode == http.StatusCreated) ||
					ref.msg != "" && body.Message != ref.msg {
					t.Errorf("moby %v %s %s: %d %q, want %d %q", tc.moby, method, path, resp.StatusCode, body.Message,
						ref.status, ref.msg)
				}
			}
		}
	}
}
