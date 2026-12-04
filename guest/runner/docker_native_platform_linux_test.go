package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"testing"
)

func TestNativeGuestPlatform(t *testing.T) {
	platform, err := requestedPlatform("linux/" + runtime.GOARCH)
	if err != nil || platform == nil || platform.Architecture != runtime.GOARCH {
		t.Fatalf("native platform = %v, %v", platform, err)
	}
	if ok, reason := runsHere(*platform); !ok {
		t.Fatalf("native platform cannot run: %s", reason)
	}

	response := httptest.NewRecorder()
	engine := dockerEngine{}
	if err := engine.dispatch(response, httptest.NewRequest(http.MethodGet, "/version", nil)); err != nil {
		t.Fatal(err)
	}
	var version struct {
		Arch                 string
		Platform             struct{ Name string }
		MicropodCapabilities []string
	}
	if err := json.Unmarshal(response.Body.Bytes(), &version); err != nil {
		t.Fatal(err)
	}
	if version.Arch != runtime.GOARCH || version.Platform.Name != "Micropod" {
		t.Fatalf("unexpected engine identity: %+v", version)
	}
	if runtime.GOARCH == "amd64" && !slices.Contains(version.MicropodCapabilities, "platform-linux-amd64") {
		t.Fatalf("native AMD64 missing from capabilities: %v", version.MicropodCapabilities)
	}
}
