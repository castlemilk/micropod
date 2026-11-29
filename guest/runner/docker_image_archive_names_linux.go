package main

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"path"
	"regexp"
	"strings"

	"github.com/distribution/reference"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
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
//
// The rename reads each file exactly as containerd's importer does, into
// the same Go types with encoding/json (which matches a key to its field in
// any case, takes the last of two keys that match, and for a map merges
// them), and writes back only what those types hold. So the importer reads
// back exactly the names the rename wrote: a name under "repotags",
// "Manifests" or "Annotations", or in a second key of the same field, is
// renamed like any other.

// imageArchiveIndexLimit bounds index.json and manifest.json, which list
// images and never hold their content.
const imageArchiveIndexLimit = 8 << 20

// Annotation keys an index names its images by.
const (
	annotationImageName = "io.containerd.image.name"
	annotationRefName   = "org.opencontainers.image.ref.name"
)

// dockerArchiveManifest is an entry of Docker's manifest.json, as
// containerd's importer reads it (images/archive ImportIndex).
type dockerArchiveManifest struct {
	Config   string
	RepoTags []string
	Layers   []string
}

// renameImageArchive copies the tar archive src to dst with every image name
// in its index.json and manifest.json replaced by rename's answer; "" drops
// the name. A rename error ends the copy with it.
func renameImageArchive(dst io.Writer, src io.Reader, rename func(name string) (string, error)) error {
	return renameImageArchiveDigests(dst, src, rename, nil)
}

// renameImageArchiveDigests is renameImageArchive that also records in
// digests (when not nil) what an image the archive holds can be stored as:
// the digest of every file small enough to be an image index, manifest or
// config, and of every manifest index.json lists (loadedImage).
func renameImageArchiveDigests(dst io.Writer, src io.Reader, rename func(name string) (string, error), digests map[string]bool) error {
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
				raw, err = renameIndexJSON(raw, rename, digests)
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
		var sum hash.Hash
		var out io.Writer = tw
		if digests != nil && regular && hdr.Size <= registryManifestLimit {
			sum = sha256.New()
			out = io.MultiWriter(tw, sum)
		}
		if _, err := io.Copy(out, tr); err != nil {
			return err
		}
		if sum != nil {
			digests["sha256:"+hex.EncodeToString(sum.Sum(nil))] = true
		}
	}
}

// renameIndexJSON renames the images an OCI index.json names, read as
// containerd's import reads it (an ocispec.Index, client decodeIndex).
func renameIndexJSON(raw []byte, rename func(string) (string, error), digests map[string]bool) ([]byte, error) {
	var index ocispec.Index
	if err := json.Unmarshal(raw, &index); err != nil {
		return nil, fail(http.StatusBadRequest, "image archive: index.json is not an image index")
	}
	for i := range index.Manifests {
		manifest := &index.Manifests[i]
		if digests != nil {
			digests[manifest.Digest.String()] = true
		}
		for _, key := range []string{annotationImageName, annotationRefName} {
			value, ok := manifest.Annotations[key]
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
				delete(manifest.Annotations, key)
			} else {
				manifest.Annotations[key] = renamed
			}
		}
	}
	return json.Marshal(index)
}

// renameManifestJSON renames the RepoTags of Docker's manifest.json, read as
// containerd's import reads it: the file's first JSON value, decoded into
// dockerArchiveManifest entries. A renamed tag is written in its familiar
// form, as containerd's export writes RepoTags (and the importer normalizes
// them again); a family's own name has no shorter form.
func renameManifestJSON(raw []byte, rename func(string) (string, error)) ([]byte, error) {
	var entries []dockerArchiveManifest
	if err := json.NewDecoder(bytes.NewReader(raw)).Decode(&entries); err != nil {
		return nil, fail(http.StatusBadRequest, "image archive: manifest.json is not a list of images")
	}
	for i := range entries {
		var out []string
		for _, tag := range entries[i].RepoTags {
			renamed, err := rename(tag)
			if err != nil {
				return nil, err
			}
			if renamed != "" {
				if named, err := reference.ParseNormalizedNamed(renamed); err == nil {
					renamed = reference.FamiliarString(named)
				}
				out = append(out, renamed)
			}
		}
		entries[i].RepoTags = out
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
// name of its own, the machine's as it is, both in full. containerd's
// importer takes io.containerd.image.name as it is (no normalizing), so a
// save names an image in full, as ctr's export does for the machine's
// socket: a familiar "app:1" there would load as a record named "app:1",
// which no reference to app:1 finds. The load reads that name back on any
// socket: as it is when the family's names are shared, renamed into the
// family's own when they are its own (loadName), so save and load are one
// round trip in either mode.
func (sc imageScope) saveName(name string) (string, error) {
	public, kind := sc.publicImageName(name)
	if kind == hiddenImageName {
		return "", nil
	}
	if named, err := reference.ParseNormalizedNamed(public); err == nil {
		return named.String(), nil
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
