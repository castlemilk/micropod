package main

import (
	"archive/tar"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"regexp"
	"strings"

	"github.com/distribution/reference"
)

// The names inside an image archive (docker save, docker load).
//
// An archive names its images in two files: index.json, whose manifests
// carry io.containerd.image.name (and org.opencontainers.image.ref.name),
// and Docker's manifest.json, whose entries carry RepoTags. containerd's
// import takes a name from either as it is (io.containerd.image.name passes
// no translator), so a job family's load would write the machine's names.
// renameImageArchive copies an archive with every name in those two files
// passed through rename; the blobs are copied byte for byte, and neither
// file is content-addressed, so the images are the same images.

// imageArchiveIndexLimit bounds index.json and manifest.json, which list
// images and never hold their content.
const imageArchiveIndexLimit = 8 << 20

// Annotation keys an index names its images by.
const (
	annotationImageName = "io.containerd.image.name"
	annotationRefName   = "org.opencontainers.image.ref.name"
)

// renameImageArchive copies the tar archive src to dst with every image name
// in its index.json and manifest.json replaced by rename's answer; "" drops
// the name. A rename error ends the copy with it.
func renameImageArchive(dst io.Writer, src io.Reader, rename func(name string) (string, error)) error {
	tr := tar.NewReader(src)
	tw := tar.NewWriter(dst)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			// What follows the end (a tar's record padding) is no entry.
			if _, err := io.Copy(io.Discard, src); err != nil {
				return fail(http.StatusBadRequest, "read the image archive: "+err.Error())
			}
			return tw.Close()
		}
		if err != nil {
			return fail(http.StatusBadRequest, "read the image archive: "+err.Error())
		}
		//nolint:staticcheck // TypeRegA: an older tar may still carry it
		regular := hdr.Typeflag == tar.TypeReg || hdr.Typeflag == tar.TypeRegA
		name := path.Clean(hdr.Name)
		if regular && (name == "index.json" || name == "manifest.json") {
			if hdr.Size > imageArchiveIndexLimit {
				return fail(http.StatusBadRequest, "image archive: "+name+" is larger than an image index may be")
			}
			raw, err := io.ReadAll(tr)
			if err != nil {
				return fmt.Errorf("read the image archive's %s: %w", name, err)
			}
			if name == "index.json" {
				raw, err = renameIndexJSON(raw, rename)
			} else {
				raw, err = renameManifestJSON(raw, rename)
			}
			if err != nil {
				return err
			}
			copied := *hdr
			copied.Size = int64(len(raw))
			if err := tw.WriteHeader(&copied); err != nil {
				return err
			}
			if _, err := tw.Write(raw); err != nil {
				return err
			}
			continue
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if _, err := io.Copy(tw, tr); err != nil {
			return err
		}
	}
}

// renameIndexJSON renames the images an OCI index.json names. Its other
// fields, and each manifest's, are kept as they are.
func renameIndexJSON(raw []byte, rename func(string) (string, error)) ([]byte, error) {
	var index map[string]json.RawMessage
	if err := json.Unmarshal(raw, &index); err != nil {
		return nil, fail(http.StatusBadRequest, "image archive: index.json is not an image index")
	}
	var manifests []map[string]json.RawMessage
	if m, ok := index["manifests"]; ok {
		if err := json.Unmarshal(m, &manifests); err != nil {
			return nil, fail(http.StatusBadRequest, "image archive: index.json lists no manifests")
		}
	}
	for _, manifest := range manifests {
		var annotations map[string]string
		if a, ok := manifest["annotations"]; ok {
			if err := json.Unmarshal(a, &annotations); err != nil {
				return nil, fail(http.StatusBadRequest, "image archive: index.json has invalid annotations")
			}
		}
		if len(annotations) == 0 {
			continue
		}
		for _, key := range []string{annotationImageName, annotationRefName} {
			value, ok := annotations[key]
			// A ref name that is only a tag ("1.0") names no repository:
			// the importer's own prefix gives it one.
			if !ok || key == annotationRefName && !strings.ContainsAny(value, "/:@") {
				continue
			}
			renamed, err := rename(value)
			if err != nil {
				return nil, err
			}
			if renamed == "" {
				delete(annotations, key)
			} else {
				annotations[key] = renamed
			}
		}
		b, err := json.Marshal(annotations)
		if err != nil {
			return nil, err
		}
		manifest["annotations"] = b
	}
	if manifests != nil {
		b, err := json.Marshal(manifests)
		if err != nil {
			return nil, err
		}
		index["manifests"] = b
	}
	return json.Marshal(index)
}

// renameManifestJSON renames the RepoTags of Docker's manifest.json.
func renameManifestJSON(raw []byte, rename func(string) (string, error)) ([]byte, error) {
	var entries []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fail(http.StatusBadRequest, "image archive: manifest.json is not a list of images")
	}
	for _, entry := range entries {
		var tags []string
		if t, ok := entry["RepoTags"]; ok && string(t) != "null" {
			if err := json.Unmarshal(t, &tags); err != nil {
				return nil, fail(http.StatusBadRequest, "image archive: manifest.json has invalid RepoTags")
			}
		}
		if len(tags) == 0 {
			continue
		}
		out := make([]string, 0, len(tags))
		for _, tag := range tags {
			renamed, err := rename(tag)
			if err != nil {
				return nil, err
			}
			if renamed != "" {
				out = append(out, renamed)
			}
		}
		b, err := json.Marshal(out)
		if err != nil {
			return nil, err
		}
		entry["RepoTags"] = b
	}
	return json.Marshal(entries)
}

// loadName is the name a family's load of name writes: its own.
func (sc imageScope) loadName(name string) (string, error) {
	named, err := reference.ParseNormalizedNamed(name)
	if err != nil {
		return "", fail(http.StatusBadRequest, "image archive: invalid image name "+name)
	}
	if _, digested := named.(reference.Digested); !digested {
		named = reference.TagNameOnly(named)
	}
	return sc.imageWriteName(named)
}

// saveName is the name a family's save writes for a record: the original
// name of its own, the machine's as it is.
func (sc imageScope) saveName(name string) (string, error) {
	public, kind := sc.publicImageName(name)
	if kind == hiddenImageName {
		return "", nil
	}
	if named, err := reference.ParseNormalizedNamed(public); err == nil {
		return reference.FamiliarString(named), nil
	}
	return public, nil
}

// privateNameText finds the family names in the importer's output, to say
// them as the family knows them.
var privateNameText = regexp.MustCompile(regexp.QuoteMeta(privateImageDomain) + `/[A-Za-z0-9._/:@-]+`)

func (sc imageScope) publicText(text string) string {
	if !sc.family() || !strings.Contains(text, privateImageDomain) {
		return text
	}
	return privateNameText.ReplaceAllStringFunc(text, func(name string) string {
		if public, kind := sc.publicImageName(name); kind == ownImageName {
			if named, err := reference.ParseNormalizedNamed(public); err == nil {
				return reference.FamiliarString(named)
			}
		}
		return "(unnamed)"
	})
}
