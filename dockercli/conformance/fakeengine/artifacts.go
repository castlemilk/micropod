package fakeengine

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

// Images and containers as files: GET /images/get, POST /images/load,
// POST /images/create?fromSrc (dockerd's import; a Micropod engine answers
// "fromImage is required"), GET /containers/{id}/export, POST /commit and
// GET /images/{name}/history.

// imageTar is what a save writes: a tar whose manifest.json names the
// images and their tags, as docker's save does.
func imageTar(images []*Image, names [][]string) []byte {
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	var manifest []map[string]any
	for i, img := range images {
		id := strings.TrimPrefix(img.ID, "sha256:")
		config := []byte(fmt.Sprintf(`{"architecture":"arm64","os":"linux","config":{"Cmd":["sh"]},"created":%q}`,
			img.Created.UTC().Format(time.RFC3339)))
		_ = tw.WriteHeader(&tar.Header{Name: "blobs/sha256/" + id, Mode: 0o644, Size: int64(len(config)), ModTime: Epoch})
		_, _ = tw.Write(config)
		manifest = append(manifest, map[string]any{"Config": "blobs/sha256/" + id, "RepoTags": names[i], "Layers": []string{}})
	}
	data, _ := json.Marshal(manifest)
	_ = tw.WriteHeader(&tar.Header{Name: "manifest.json", Mode: 0o644, Size: int64(len(data)), ModTime: Epoch})
	_, _ = tw.Write(data)
	_ = tw.Close()
	return b.Bytes()
}

func (e *Engine) save(w http.ResponseWriter, r *http.Request, refs []string) *apiError {
	if !e.Moby && len(r.URL.Query()["platform"]) > 0 {
		return &apiError{501, "platform-specific image export is unavailable"}
	}
	var images []*Image
	var names [][]string
	for _, ref := range refs {
		img := e.findImage(ref)
		if img == nil {
			return &apiError{404, "No such image: " + ref}
		}
		images = append(images, img)
		var tags []string
		for _, t := range img.RepoTags {
			if strings.HasPrefix(t, strings.TrimPrefix(ref, "docker.io/library/")) {
				tags = append(tags, t)
			}
		}
		names = append(names, tags)
	}
	w.Header().Set("Content-Type", "application/x-tar")
	w.WriteHeader(200)
	_, _ = w.Write(imageTar(images, names))
	return nil
}

func (e *Engine) load(w http.ResponseWriter, r *http.Request, body []byte) *apiError {
	tr := tar.NewReader(bytes.NewReader(body))
	var manifest []struct {
		Config   string
		RepoTags []string
	}
	for {
		hdr, err := tr.Next()
		if err != nil {
			break
		}
		if hdr.Name == "manifest.json" {
			data, _ := io.ReadAll(tr)
			_ = json.Unmarshal(data, &manifest)
		}
	}
	if len(manifest) == 0 {
		return &apiError{500, "unexpected EOF"}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	enc := json.NewEncoder(w)
	for _, m := range manifest {
		id := "sha256:" + strings.TrimPrefix(m.Config, "blobs/sha256/")
		img := e.findImage(id)
		if img == nil {
			img = &Image{ID: id, Size: 2097152, Created: Epoch.Add(time.Minute), Cmd: []string{"sh"}}
			e.images = append(e.images, img)
		}
		for _, t := range m.RepoTags {
			e.untag(t)
			img.RepoTags = append(img.RepoTags, t)
			_ = enc.Encode(map[string]string{"stream": "Loaded image: " + t + "\n"})
		}
		if len(m.RepoTags) == 0 {
			_ = enc.Encode(map[string]string{"stream": "Loaded image ID: " + id + "\n"})
		}
	}
	return nil
}

// untag removes tag from whichever image has it.
func (e *Engine) untag(tag string) {
	for _, img := range e.images {
		kept := img.RepoTags[:0]
		for _, t := range img.RepoTags {
			if t != tag {
				kept = append(kept, t)
			}
		}
		img.RepoTags = kept
	}
}

func (e *Engine) importImage(w http.ResponseWriter, r *http.Request, body []byte) *apiError {
	if !e.Moby {
		return &apiError{400, "fromImage is required"}
	}
	if q(r, "fromSrc") != "-" {
		return &apiError{500, "Get \"" + q(r, "fromSrc") + "\": dial tcp: lookup host: no such host"}
	}
	// dockerd takes the tarball compressed, as it takes it plain.
	var archive io.Reader = bytes.NewReader(body)
	if zr, err := gzip.NewReader(bytes.NewReader(body)); err == nil {
		archive = zr
	}
	if _, err := tar.NewReader(archive).Next(); err != nil {
		return &apiError{500, "archive/tar: invalid tar header"}
	}
	e.seq++
	img := &Image{ID: "sha256:" + ID("import", e.seq), Size: int64(len(body)), Created: Epoch.Add(time.Hour)}
	if repo := q(r, "repo"); repo != "" {
		tag := q(r, "tag")
		if !strings.Contains(repo[strings.LastIndex(repo, "/")+1:], ":") && tag == "" {
			tag = "latest"
		}
		name := strings.TrimPrefix(strings.TrimPrefix(repo, "docker.io/"), "library/")
		if tag != "" {
			name += ":" + tag
		}
		e.untag(name)
		img.RepoTags = []string{name}
	}
	e.images = append(e.images, img)
	writeJSON(w, 200, map[string]string{"status": img.ID})
	return nil
}

func (e *Engine) exportContainer(w http.ResponseWriter, c *Container) {
	w.Header().Set("Content-Type", "application/x-tar")
	w.WriteHeader(200)
	tw := tar.NewWriter(w)
	var names []string
	for name := range c.Files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		f := c.Files[name]
		hdr := &tar.Header{Name: strings.TrimPrefix(name, "/"), Mode: int64(f.mode.Perm()), ModTime: Epoch}
		switch {
		case f.dir:
			hdr.Typeflag, hdr.Name = tar.TypeDir, hdr.Name+"/"
		case f.mode&os.ModeSymlink != 0:
			hdr.Typeflag, hdr.Linkname = tar.TypeSymlink, f.data
		default:
			hdr.Typeflag, hdr.Size = tar.TypeReg, int64(len(f.data))
		}
		_ = tw.WriteHeader(hdr)
		if hdr.Typeflag == tar.TypeReg {
			_, _ = io.WriteString(tw, f.data)
		}
	}
	_ = tw.Close()
}

func (e *Engine) commit(w http.ResponseWriter, r *http.Request) *apiError {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.findContainer(q(r, "container"))
	if c == nil {
		return noSuchContainer(q(r, "container"))
	}
	e.seq++
	img := &Image{ID: "sha256:" + ID("commit", e.seq), Size: 2097152 + 4096, Created: Epoch.Add(2 * time.Hour),
		Cmd: c.Cmd, Labels: map[string]string{}}
	for _, ch := range r.URL.Query()["changes"] {
		if k, v, ok := strings.Cut(ch, " "); ok && strings.EqualFold(k, "LABEL") {
			lk, lv, _ := strings.Cut(v, "=")
			img.Labels[lk] = strings.Trim(lv, `"`)
		}
	}
	if repo := q(r, "repo"); repo != "" {
		name := strings.TrimPrefix(strings.TrimPrefix(repo, "docker.io/"), "library/") + ":" + q(r, "tag")
		e.untag(name)
		img.RepoTags = []string{name}
	}
	e.images = append(e.images, img)
	writeJSON(w, 201, map[string]string{"Id": img.ID})
	return nil
}

func (e *Engine) history(w http.ResponseWriter, ref string) *apiError {
	img := e.findImage(ref)
	if img == nil {
		return &apiError{404, "No such image: " + ref}
	}
	created := img.Created.Unix()
	writeJSON(w, 200, []map[string]any{
		{"Id": img.ID, "Created": created, "CreatedBy": "/bin/sh -c #(nop)  CMD [\"sh\"]", "Tags": img.RepoTags,
			"Size": 0, "Comment": ""},
		{"Id": "<missing>", "Created": created - 60, "CreatedBy": "/bin/sh -c #(nop) ADD file:" + ID("layer", 7) +
			" in / \t", "Tags": nil, "Size": img.Size, "Comment": "buildkit.dockerfile.v0"},
		{"Id": "<missing>", "Created": 946684700, "CreatedBy": "", "Tags": nil, "Size": 0, "Comment": "very old"},
	})
	return nil
}
