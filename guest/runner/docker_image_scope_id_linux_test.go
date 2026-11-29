package main

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// publishWithID makes the registry serve under tag a manifest of its own that
// runs the image id: images whose IDs share a prefix.
func (w *imageWorld) publishWithID(tag, id string) {
	desc, _ := w.image("manifest of " + tag)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.configOf[desc.Digest] = id
	w.registry[worldName(w.t, tag)] = desc
}

// otherHex is a hex digit that is not c.
func otherHex(c byte) string {
	if c == '0' {
		return "1"
	}
	return "0"
}

// inspectID is the image ID an inspect of ref through ctx answers with, and
// its status code.
func inspectID(t *testing.T, s *dockerEngine, ctx context.Context, ref string) (int, string) {
	t.Helper()
	code, body := imageCall(t, s, ctx, http.MethodGet, ref+"/json", nil)
	var inspect struct{ Id string }
	if code == http.StatusOK {
		if err := json.Unmarshal([]byte(body), &inspect); err != nil {
			t.Fatalf("inspect %s: %v", ref, err)
		}
	}
	return code, inspect.Id
}

// listedIDs are the image IDs a listing through ctx shows, by their tags.
func listedIDs(t *testing.T, s *dockerEngine, ctx context.Context) map[string][]string {
	t.Helper()
	var rows []struct {
		Id       string
		RepoTags []string
	}
	if err := json.Unmarshal([]byte(mustCall(t, s, ctx, http.MethodGet, "json", http.StatusOK)), &rows); err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for _, row := range rows {
		out[row.Id] = row.RepoTags
	}
	return out
}

// The prefix walk the proof ran with imageNames family: a trusted job pulled
// busybox:1.35.0, an image the machine never held, through its own socket.
// An untrusted job never saw it by its tag, so it asked for image ID
// prefixes (docker image inspect sha256:<prefix>), which answered 404 for
// none, 200 for one and 409 for several; 32 requests gave it the full ID,
// and it ran the image, tagged it as its own and read it. An image is there
// by its ID, or a prefix of it, only for a family that may list it: one it
// or the machine names, or one a container of its own holds. A prefix that
// another family's images share with it is not ambiguous to it.
func TestAnotherFamilysImageIsNotThereByItsID(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	s.node.runtime = noRuntimeContainers{}
	host, f, g, h := context.Background(), onSocket(jobF), onSocket(jobG), onHeader("gha-runner-9")
	golang := w.publish("golang:1", "golang")
	pull(t, s, host, "golang:1")
	secret := w.publish("busybox:1.35.0", "job G's busybox, pulled with its credentials")
	pull(t, s, g, "busybox:1.35.0")
	if got := w.resolve(secret); got != secret {
		t.Fatalf("job G's pull left no config-ID record for %s", secret)
	}
	hexID := strings.TrimPrefix(secret, "sha256:")
	// Job F's own image shares the first 3 digits of job G's ID; a header
	// family's the first 5.
	mine := "sha256:" + hexID[:3] + otherHex(hexID[3]) + strings.Repeat("0", 60)
	w.publishWithID("mine:1", mine)
	pull(t, s, f, "mine:1")
	other := "sha256:" + hexID[:5] + otherHex(hexID[5]) + strings.Repeat("1", 58)
	w.publishWithID("other:1", other)
	pull(t, s, onHeader("gha-runner-10"), "other:1")

	// What each family may see, and so name by an ID prefix.
	sees := map[string][]string{
		"job F's socket":  {golang, mine},
		"a header family": {golang},
		"job G's socket":  {golang, secret},
	}
	ctxOf := map[string]context.Context{"job F's socket": f, "a header family": h, "job G's socket": g}
	for name, ctx := range ctxOf {
		for n := 1; n <= 64; n++ {
			prefix := "sha256:" + hexID[:n]
			var matches []string
			for _, id := range sees[name] {
				if strings.HasPrefix(id, prefix) {
					matches = append(matches, id)
				}
			}
			code, id := inspectID(t, s, ctx, prefix)
			switch len(matches) {
			case 0:
				if code != http.StatusNotFound {
					t.Errorf("%s: inspect %s answered %d %s, want 404", name, prefix, code, id)
				}
			case 1:
				if code != http.StatusOK || id != matches[0] {
					t.Errorf("%s: inspect %s answered %d %s, want %s", name, prefix, code, id, matches[0])
				}
			default:
				if code != http.StatusConflict {
					t.Errorf("%s: inspect %s answered %d %s, want 409 (ambiguous among %v)", name, prefix, code, id, matches)
				}
			}
		}
	}
	for name, ctx := range map[string]context.Context{"job F's socket": f, "a header family": h} {
		for _, ref := range []string{secret, hexID, hexID[:12]} {
			if code, id := inspectID(t, s, ctx, ref); code != http.StatusNotFound {
				t.Errorf("%s: inspect of job G's image as %s answered %d %s, want 404", name, ref, code, id)
			}
			if got := runs(t, s, ctx, ref); got != "" {
				t.Errorf("%s: a create of job G's image as %s runs %s, want none", name, ref, got)
			}
		}
		for _, call := range []struct{ method, target string }{
			{http.MethodPost, secret + "/tag?repo=stolen&tag=1"},
			{http.MethodPost, hexID[:12] + "/tag?repo=stolen&tag=2"},
			{http.MethodGet, secret + "/history"},
			{http.MethodDelete, secret},
			{http.MethodDelete, hexID[:12] + "?force=1"},
			{http.MethodGet, secret + "/get"},
			{http.MethodGet, hexID[:12] + "/get"},
		} {
			if code, body := imageCall(t, s, ctx, call.method, call.target, nil); code != http.StatusNotFound {
				t.Errorf("%s: %s %s answered %d %s, want 404", name, call.method, call.target, code, body)
			}
		}
		if _, listed := listedIDs(t, s, ctx)[secret]; listed {
			t.Errorf("%s lists job G's image", name)
		}
	}
	if got := runs(t, s, g, hexID[:12]); got != secret {
		t.Errorf("job G's create of its own image by a short ID runs %q, want %s", got, secret)
	}
	if got := runs(t, s, f, golang); got != golang {
		t.Errorf("job F's create of the machine's image by its ID runs %q, want %s", got, golang)
	}
	if code, id := inspectID(t, s, host, secret); code != http.StatusOK || id != secret {
		t.Errorf("the machine's socket inspects job G's image by its ID: %d %s", code, id)
	}

	// An image a container of job F's own holds is job F's to see by its ID,
	// and to list untagged, whoever names it.
	s.containers["fc"] = &dockerContainer{dockerRecord: dockerRecord{ID: "fc", ImageID: secret, CreatedBy: jobF}}
	if code, id := inspectID(t, s, f, secret); code != http.StatusOK || id != secret {
		t.Errorf("job F inspects the image its own container holds: %d %s, want it", code, id)
	}
	if tags, listed := listedIDs(t, s, f)[secret]; !listed || len(tags) != 0 {
		t.Errorf("job F lists the image its own container holds as %v (listed %v), want it untagged", tags, listed)
	}
	if code, _ := inspectID(t, s, h, secret); code != http.StatusNotFound {
		t.Errorf("a header family inspects job F's container's image: %d, want 404", code)
	}
	delete(s.containers, "fc")
	if code, _ := inspectID(t, s, f, secret); code != http.StatusNotFound {
		t.Errorf("job F inspects job G's image once its container is gone: %d, want 404", code)
	}
	// A header family's own container: the host created it with the family's
	// label.
	s.containers["hc"] = &dockerContainer{dockerRecord: dockerRecord{ID: "hc", ImageID: secret, Config: dockerConfig{Labels: map[string]string{familyLabel: "gha-runner-9"}}}}
	if code, id := inspectID(t, s, h, secret); code != http.StatusOK || id != secret {
		t.Errorf("a header family inspects the image its own container holds: %d %s, want it", code, id)
	}
	if code, _ := inspectID(t, s, f, secret); code != http.StatusNotFound {
		t.Errorf("job F inspects a header family's container's image: %d, want 404", code)
	}
	delete(s.containers, "hc")
}

// An image nothing names any more (its tag moved, or every name of it went)
// is listed, and found by its ID, only on the machine's socket and for a
// family whose own container holds it.
func TestAnUnnamedImageIsTheMachinesUnlessAFamilysContainerHoldsIt(t *testing.T) {
	w := newImageWorld(t)
	s := scopeEngine(t, w, familyNamesPolicy)
	host, f := context.Background(), onSocket(jobF)
	old := w.publish("golang:1", "golang 1.27.3")
	pull(t, s, host, "golang:1")
	w.publish("golang:1", "golang 1.27.4")
	pull(t, s, host, "golang:1")
	w.mu.Lock()
	for name := range w.records {
		if strings.Contains(name, "@") && w.configOf[w.records[name].GetTarget().GetDigest()] == old {
			delete(w.records, name) // the old image's repo@digest: it is untagged and undigested now
		}
	}
	w.mu.Unlock()
	if _, listed := listedIDs(t, s, host)[old]; !listed {
		t.Fatalf("the machine does not list its old golang")
	}
	if _, listed := listedIDs(t, s, f)[old]; listed {
		t.Errorf("job F lists the machine's unnamed image")
	}
	if code, _ := inspectID(t, s, f, old); code != http.StatusNotFound {
		t.Errorf("job F inspects the machine's unnamed image: %d, want 404", code)
	}
	s.containers["fc"] = &dockerContainer{dockerRecord: dockerRecord{ID: "fc", ImageID: old, CreatedBy: jobF}}
	if code, id := inspectID(t, s, f, old); code != http.StatusOK || id != old {
		t.Errorf("job F inspects the image its container holds: %d %s", code, id)
	}
	if ids := listedIDs(t, s, f); !slices.Contains(mapKeys(ids), old) {
		t.Errorf("job F does not list the image its container holds: %v", ids)
	}
}

func mapKeys(m map[string][]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
