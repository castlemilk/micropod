package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// engineFields checks, with the raw API, that a create body cannot set the
// engine's own record of a container: a volume its MicropodAnonymousVolumes
// names is not the container's anonymous volume, so it is removed neither
// when the create fails (a bind the socket may not make) nor by rm -v. The
// names are a volume of this job's, the same volume as a path through the
// volume store ("../volumes/NAME", the traversal the field would give), and
// TC_FOREIGN_VOLUME, another job's volume, which the gate checks from the
// machine's socket afterwards.
func engineFields(ctx context.Context) {
	host := os.Getenv("DOCKER_HOST")
	if host != "" && !strings.HasPrefix(host, "unix://") {
		return
	}
	socket := strings.TrimPrefix(host, "unix://")
	if socket == "" {
		socket = "/var/run/docker.sock"
	}
	client := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		}}}
	call := func(method, path string, body any) (int, []byte, error) {
		var r io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				return 0, nil, err
			}
			r = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(ctx, method, "http://docker"+path, r)
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, bytes.TrimSpace(b), nil
	}

	// Each flow names a volume of its own, so each answers on its own.
	victim := func(flow string) (string, error) {
		name := fmt.Sprintf("tcgo-%s-%d", flow, time.Now().UnixNano())
		code, b, err := call("POST", "/volumes/create", map[string]any{"Name": name, "Labels": map[string]string{"sweep": "tc-go"}})
		if err == nil && code != http.StatusCreated {
			err = fmt.Errorf("volume create: %d %s", code, b)
		}
		return name, err
	}
	names := func(victim string) []string {
		names := []string{victim, "../volumes/" + victim}
		if foreign := os.Getenv("TC_FOREIGN_VOLUME"); foreign != "" {
			names = append(names, foreign)
		}
		return names
	}
	kept := func(victim string) error {
		code, b, err := call("GET", "/volumes/"+victim, nil)
		if err == nil && code != http.StatusOK {
			err = fmt.Errorf("the volume the body named is gone: %d %s", code, b)
		}
		return err
	}
	remove := func(created []byte) error {
		var c struct{ Id string }
		if err := json.Unmarshal(created, &c); err != nil || c.Id == "" {
			return fmt.Errorf("create answered %s", created)
		}
		code, b, err := call("DELETE", "/containers/"+c.Id+"?v=1&force=1", nil)
		if err == nil && code != http.StatusNoContent {
			err = fmt.Errorf("rm -v: %d %s", code, b)
		}
		return err
	}
	labels := map[string]string{"sweep": "tc-go"}

	// A create that fails after the engine makes a create's anonymous volumes
	// (the bind: outside the workspace, or outside the family owner's binds).
	name, err := victim("failed-create")
	code := 0
	if err == nil {
		defer call("DELETE", "/volumes/"+name+"?force=1", nil)
		var b []byte
		code, b, err = call("POST", "/containers/create", map[string]any{"Image": "alpine:3.20", "Labels": labels,
			"HostConfig": map[string]any{"Binds": []string{"/etc:/host-etc"}}, "MicropodAnonymousVolumes": names(name)})
		if err == nil && code == http.StatusCreated {
			err = remove(b)
		}
	}
	if err == nil {
		err = kept(name)
	}
	if err != nil {
		err = fmt.Errorf("%w (the create answered %d)", err, code)
	}
	report("engine-fields.failed-create", err, "the create answered ", code)

	// A create that goes through, then rm -v.
	name, err = victim("rm-v")
	if err == nil {
		defer call("DELETE", "/volumes/"+name+"?force=1", nil)
		var b []byte
		code, b, err = call("POST", "/containers/create", map[string]any{"Image": "alpine:3.20", "Labels": labels, "MicropodAnonymousVolumes": names(name)})
		if err == nil && code != http.StatusCreated {
			err = fmt.Errorf("create: %d %s", code, b)
		}
		if err == nil {
			err = remove(b)
		}
	}
	if err == nil {
		err = kept(name)
	}
	report("engine-fields.rm-v", err)
}
