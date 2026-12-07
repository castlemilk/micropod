package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
)

// The volume list's name filter is Docker's (dockerNameFilterMatch), as the
// network list's: the name itself, or a regular expression found in it, so
// compose's and kind's anchored lookups find their volume and only it.
func TestDockerVolumeListNameFilter(t *testing.T) {
	useVolumeStore(t)
	for _, name := range []string{"app_data", "app_data_backup", "appXdata", "other"} {
		if err := ensureVolume(name, nil); err != nil {
			t.Fatal(err)
		}
	}
	s := &dockerEngine{containers: map[string]*dockerContainer{}}
	for _, tc := range []struct {
		filters string
		want    []string
	}{
		{`{"name":["^app_data$"]}`, []string{"app_data"}},
		{`{"name":{"^other$":true}}`, []string{"other"}},
		{`{"name":["app_data"]}`, []string{"app_data", "app_data_backup"}},
		{`{"name":["app.data$"]}`, []string{"appXdata", "app_data"}},
		{`{"name":["^app_data$","^other$"]}`, []string{"app_data", "other"}},
		{`{"name":["["]}`, nil},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/volumes?"+url.Values{"filters": {tc.filters}}.Encode(), nil)
		if err := s.volumes(w, r, ""); err != nil {
			t.Fatalf("%s: %v", tc.filters, err)
		}
		var body struct{ Volumes []volumeInfo }
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: %s", tc.filters, w.Body)
		}
		var got []string
		for _, v := range body.Volumes {
			got = append(got, v.Name)
		}
		slices.Sort(got)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: listed %v, want %v", tc.filters, got, tc.want)
		}
	}
}
