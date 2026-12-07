package fakeengine

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/distribution/reference"
)

// The registry side of the world: one private registry whose login is
// ok-user/ok-pass (or token-user/token-pass, answered with an identity
// token), and Docker Hub's search.

const privateRegistry = "registry.example"

// identityToken is what the registry gives token-user's login.
const identityToken = "tok-abc"

type authConfig struct {
	Username      string `json:"username"`
	Password      string `json:"password"`
	ServerAddress string `json:"serveraddress"`
	IdentityToken string `json:"identitytoken"`
}

// authorized reports whether a request's X-Registry-Auth carries a login
// the private registry takes.
func authorized(r *http.Request) bool {
	data, err := base64.URLEncoding.DecodeString(r.Header.Get("X-Registry-Auth"))
	if err != nil {
		return false
	}
	var a authConfig
	if json.Unmarshal(data, &a) != nil {
		return false
	}
	return a.Username == "ok-user" && a.Password == "ok-pass" || a.IdentityToken == identityToken
}

// login is POST /auth: the engine asks the registry.
func (e *Engine) login(w http.ResponseWriter, body []byte) *apiError {
	var a authConfig
	if json.Unmarshal(body, &a) != nil {
		return &apiError{400, "invalid registry authentication"}
	}
	server := a.ServerAddress
	if server == "" || server == "https://index.docker.io/v1/" {
		server = "registry-1.docker.io"
	}
	switch {
	case a.Username == "ok-user" && a.Password == "ok-pass":
		writeJSON(w, 200, map[string]string{"Status": "Login Succeeded"})
	case a.Username == "token-user" && a.Password == "token-pass":
		writeJSON(w, 200, map[string]string{"Status": "Login Succeeded", "IdentityToken": identityToken})
	default:
		return &apiError{401, fmt.Sprintf("login attempt to https://%s/v2/ failed with status: 401 Unauthorized",
			strings.TrimPrefix(strings.TrimPrefix(server, "https://"), "http://"))}
	}
	return nil
}

// push is POST /images/{name}/push: every local tag of name (or the one
// asked for) sent, with dockerd's progress messages.
func (e *Engine) push(w http.ResponseWriter, r *http.Request, name string) *apiError {
	if q(r, "platform") != "" && !e.Moby {
		return &apiError{501, "platform-specific image push is unavailable"}
	}
	short := strings.TrimPrefix(strings.TrimPrefix(name, "docker.io/"), "library/")
	tag := q(r, "tag")
	var found []*Image
	var tags []string
	for _, img := range e.images {
		for _, t := range img.RepoTags {
			i := strings.LastIndex(t, ":")
			if t[:i] == short && (tag == "" || t[i+1:] == tag) {
				found, tags = append(found, img), append(tags, t[i+1:])
			}
		}
	}
	if len(found) == 0 {
		want := short
		if tag != "" {
			want += ":" + tag
		}
		return &apiError{404, "An image does not exist locally with the tag: " + want}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	enc := json.NewEncoder(w)
	_ = enc.Encode(map[string]any{"status": "The push refers to repository [" + name + "]"})
	if strings.HasPrefix(name, privateRegistry+"/") && !authorized(r) {
		msg := "unauthorized: authentication required"
		_ = enc.Encode(map[string]any{"errorDetail": map[string]string{"message": msg}, "error": msg})
		return nil
	}
	for i, img := range found {
		layer := ID("layer", len(img.ID))[:12]
		digest := "sha256:" + ID("pushed", i+len(tags[i]))
		for _, m := range []map[string]any{
			{"status": "Preparing", "progressDetail": map[string]any{}, "id": layer},
			{"status": "Pushing", "progressDetail": map[string]any{"current": 1048576, "total": 2097152},
				"progress": "[=========================>                         ]  1.049MB/2.097MB", "id": layer},
			{"status": "Pushed", "progressDetail": map[string]any{}, "id": layer},
			{"status": fmt.Sprintf("%s: digest: %s size: 528", tags[i], digest)},
			{"progressDetail": map[string]any{}, "aux": map[string]any{"Tag": tags[i], "Digest": digest, "Size": 528}},
		} {
			_ = enc.Encode(m)
		}
	}
	return nil
}

type searchResult struct {
	StarCount   int    `json:"star_count"`
	IsOfficial  bool   `json:"is_official"`
	Name        string `json:"name"`
	IsAutomated bool   `json:"is_automated"`
	Description string `json:"description"`
}

var hubResults = []searchResult{
	{StarCount: 3420, IsOfficial: true, Name: "busybox", Description: "Busybox base image."},
	{StarCount: 42, Name: "radial/busyboxplus", Description: "Full-chain, Internet enabled, busybox made from scratch. Comes in git and cURL flavors.\nSecond line"},
	{StarCount: 7, Name: "someone/busybox-tools", Description: "Tools\r\non busybox"},
	{StarCount: 0, Name: "nobody/busybox"},
}

// search is GET /images/search as dockerd answers it (a Micropod engine
// does not search: 501).
func (e *Engine) search(w http.ResponseWriter, r *http.Request) *apiError {
	if !e.Moby {
		return &apiError{501, "unsupported image operation"}
	}
	f := parseFilters(r)
	for k := range f {
		if k != "is-automated" && k != "is-official" && k != "stars" {
			return &apiError{400, "invalid filter '" + k + "'"}
		}
	}
	boolean := func(k string) (bool, *apiError) {
		v, ok := f[k]
		if !ok {
			return false, nil
		}
		no, yes := v["0"] || v["false"], v["1"] || v["true"]
		if no == yes {
			var vals []string
			for x := range v {
				vals = append(vals, x)
			}
			return false, &apiError{400, fmt.Sprintf("invalid filter '%s=%v'", k, vals)}
		}
		return yes, nil
	}
	automated, err := boolean("is-automated")
	if err != nil {
		return err
	}
	official, err := boolean("is-official")
	if err != nil {
		return err
	}
	stars := 0
	for v := range f["stars"] {
		n, convErr := strconv.Atoi(v)
		if convErr != nil {
			return &apiError{400, fmt.Sprintf("invalid filter 'stars=%s': %v", v, convErr)}
		}
		stars = max(stars, n)
	}
	limit := 25
	if v := q(r, "limit"); v != "" {
		limit, _ = strconv.Atoi(v)
	}
	if limit < 1 || limit > 100 {
		return &apiError{400, fmt.Sprintf("limit %d is outside the range of [1, 100]", limit)}
	}
	out := []searchResult{}
	if !automated {
		for _, res := range hubResults[:min(limit, len(hubResults))] {
			if _, ok := f["is-official"]; ok && res.IsOfficial != official {
				continue
			}
			if res.StarCount < stars {
				continue
			}
			out = append(out, res)
		}
	}
	writeJSON(w, 200, out)
	return nil
}

// RegistryObject is a manifest or index as a registry serves it.
type RegistryObject struct {
	MediaType string
	Data      []byte
}

// Registry is what the engine's registry reads find (GET
// /micropod/registry/manifest and /blob, as the Micropod engine serves them
// for `docker buildx imagetools`): manifests by reference (tag or digest,
// normalized), blobs by repository@digest; a private repository's need the
// private registry's login.
type Registry struct {
	Manifests map[string]RegistryObject
	Blobs     map[string][]byte
	Private   map[string]bool
}

// SetRegistry gives the engine's registry reads what they find.
func (e *Engine) SetRegistry(r *Registry) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.registry = r
}

// registryRead answers a registry read as the Micropod engine does: the
// bytes as served, the media type the registry named, the digest, and the
// registry's own words when it refuses.
func (e *Engine) registryRead(w http.ResponseWriter, r *http.Request, blob bool) *apiError {
	e.mu.Lock()
	reg := e.registry
	e.mu.Unlock()
	if reg == nil {
		return &apiError{501, "operation is unavailable on the Micropod native engine"}
	}
	ref := q(r, "ref")
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return &apiError{400, fmt.Sprintf("invalid reference %q: %v", ref, err)}
	}
	named = reference.TagNameOnly(named)
	repo := named.Name()
	if reg.Private[repo] && !authorized(r) {
		path := strings.TrimPrefix(repo, reference.Domain(named)+"/")
		return &apiError{401, fmt.Sprintf("failed to authorize: failed to fetch anonymous token: unexpected status from GET "+
			"request to https://%s/token?scope=repository%%3A%s%%3Apull&service=%s: 401 Unauthorized",
			reference.Domain(named), url.QueryEscape(path), reference.Domain(named))}
	}
	if blob {
		data, ok := reg.Blobs[named.String()]
		if !ok {
			return &apiError{404, named.String() + ": not found"}
		}
		if q(r, "size") != strconv.Itoa(len(data)) {
			return &apiError{500, "the blob does not match the registry's descriptor"}
		}
		writeRegistry(w, "application/octet-stream", data)
		return nil
	}
	obj, ok := reg.Manifests[named.String()]
	if !ok {
		return &apiError{404, named.String() + ": not found"}
	}
	writeRegistry(w, obj.MediaType, obj.Data)
	return nil
}

func writeRegistry(w http.ResponseWriter, mediaType string, data []byte) {
	sum := sha256.Sum256(data)
	w.Header()["Content-Type"] = []string{mediaType}
	w.Header().Set("Docker-Content-Digest", "sha256:"+hex.EncodeToString(sum[:]))
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(200)
	_, _ = w.Write(data)
}
