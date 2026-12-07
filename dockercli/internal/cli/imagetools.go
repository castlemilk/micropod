package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"text/template"

	"github.com/containerd/platforms"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/spf13/cobra"

	"github.com/castlemilk/micropod/dockercli/internal/engine"
)

// `docker buildx imagetools`: an image as its registry holds it. buildx
// reads the registry itself with the logins of docker's configuration;
// Micropod's stored logins go only to Micropod's engine (registry.go), so
// this command asks the engine to read (GET /micropod/registry/manifest and
// /blob, guest/runner/docker_registry_read_linux.go) with the login a pull
// sends, and the engine reads with its pulls' resolver, hosts directory
// and TLS rules. What it prints is buildx v0.39.1's (util/imagetools,
// printers.go and loader.go), checked against it on recorded registry
// content (imagetools_test.go).

const (
	registryManifestPath = "/micropod/registry/manifest"
	registryBlobPath     = "/micropod/registry/blob"
	// registryReadLimit is the most the engine reads of one manifest or
	// blob (registryManifestLimit), Docker's limit for a manifest.
	registryReadLimit = 4 << 20
	// maxIndexDepth is how deep indexes may nest in one image.
	maxIndexDepth = 8

	mediaTypeDockerManifest = "application/vnd.docker.distribution.manifest.v2+json"
	mediaTypeDockerList     = "application/vnd.docker.distribution.manifest.list.v2+json"
	mediaTypeInToto         = "application/vnd.in-toto+json"
	predicateSPDX           = "https://spdx.dev/Document"
	predicateSLSA           = "https://slsa.dev/provenance/"
)

// maxImageReads is the most manifests and blobs one command reads: an index
// may list any number of entries (each read once).
var maxImageReads = 1000

// The annotations that name the image an attestation manifest is about.
var attestationReferences = []string{"com.docker.reference.digest", "vnd.docker.reference.digest"}

var inTotoDSSE = regexp.MustCompile(`application/vnd\.in-toto\..*\+dsse`)

func (c *CLI) imagetoolsCommand() *cobra.Command {
	return c.group("imagetools", "Commands to work on images in registry",
		c.imagetoolsInspectCommand(), c.imagetoolsCreateCommand())
}

func (c *CLI) imagetoolsInspectCommand() *cobra.Command {
	var format string
	var raw bool
	cmd := &cobra.Command{
		Use:   "inspect [OPTIONS] NAME",
		Short: "Show details of an image in the registry",
		Args:  exactly(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := c.runImagetoolsInspect(cmd, args[0], format, raw); err != nil {
				return buildxError(err)
			}
			return nil
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&format, "format", "", "Format the output using the given Go template")
	fl.BoolVar(&raw, "raw", false, "Show original, unformatted JSON manifest")
	return cmd
}

// imagetoolsCreateCommand is not served: it pushes a manifest list, which
// the engine's registry reads do not do.
func (c *CLI) imagetoolsCreateCommand() *cobra.Command {
	return &cobra.Command{
		Use:                "create [OPTIONS] [SOURCE...]",
		Short:              "Create a new image based on source images (not served yet)",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return &StatusError{Status: "micropod docker: `docker buildx imagetools create` is not supported yet: " +
				"Micropod's docker reads registries through the Micropod engine, which does not push a manifest " +
				"list made of other images; `docker buildx build --platform linux/amd64,linux/arm64 --push -t NAME .` " +
				"builds and pushes one (" + DocsURL + ")", Code: exitFailure}
		},
	}
}

// buildxError is an error as buildx prints it.
func buildxError(err error) error {
	var status *StatusError
	if errors.As(err, &status) {
		return err
	}
	return &StatusError{Status: "ERROR: " + err.Error(), Code: exitFailure}
}

func (c *CLI) runImagetoolsInspect(cmd *cobra.Command, name, format string, raw bool) error {
	if format != "" && raw {
		return errors.New("format and raw cannot be used together")
	}
	if strings.HasPrefix(name, "oci-layout://") {
		return errors.New("micropod docker: an OCI layout (oci-layout://) is not served yet; imagetools reads registries")
	}
	named, err := reference.ParseNormalizedNamed(name)
	if err != nil {
		return err
	}
	named = reference.TagNameOnly(named)
	client, ctx, err := c.api(cmd)
	if err != nil {
		return err
	}
	r := &registryReader{c: c, ctx: ctx, client: client, repo: reference.TrimNamed(named)}
	root, err := r.read(registryManifestPath, named, nil)
	if err != nil {
		return err
	}
	// buildx reads every answer as an index first, --raw too.
	var index ocispec.Index
	if err := json.Unmarshal(root.data, &index); err != nil {
		return err
	}
	if raw {
		_, err := c.streams.Out.Write(root.data) // as is: callers hash it
		return err
	}
	if format == "" {
		return printImage(c.streams.Out, named, root, index)
	}
	tpl, err := template.New("").Funcs(template.FuncMap{"json": imagetoolsJSON}).Parse(format)
	if err != nil {
		return err
	}
	if wholeManifest.MatchString(strings.TrimSpace(tpl.Root.String())) {
		return printImage(c.streams.Out, named, root, index)
	}
	in := imagetoolsInput{Name: name, Manifest: manifestOf(root, index), load: &imageLoad{r: r, root: root}}
	// Printed once whole: buildx reads the images before the template runs,
	// so a read that fails prints nothing.
	var out bytes.Buffer
	if err := tpl.Execute(&out, in); err != nil {
		return err
	}
	_, err = c.streams.Out.Write(out.Bytes())
	return err
}

var wholeManifest = regexp.MustCompile(`^\{\{\s*\.Manifest\s*\}\}$`)

// imagetoolsJSON is buildx's json: indented by two spaces. An error (an
// image that could not be read) fails the template, where buildx would
// have failed before it.
func imagetoolsJSON(v any) (string, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	return string(b), err
}

// registryContent is a manifest, index or blob as its registry served it.
type registryContent struct {
	mediaType string
	digest    digest.Digest
	data      []byte
}

// registryReader reads one repository through the engine.
type registryReader struct {
	c      *CLI
	ctx    context.Context
	client *engine.Client
	repo   reference.Named
	// blobs are the blobs read so far: a config is read for a platform and
	// again for the image.
	blobs map[digest.Digest][]byte
	// reads counts the engine reads, at most maxImageReads.
	reads int
}

// read asks the engine for what named names (path: the manifest or blob
// route), with the login a pull sends for its registry (registryRequest),
// and checks it against its digest.
func (r *registryReader) read(path string, named reference.Named, q url.Values) (registryContent, error) {
	if r.reads++; r.reads > maxImageReads {
		return registryContent{}, fmt.Errorf("micropod docker: the image reaches more than %d manifests and blobs; "+
			"imagetools reads at most that many", maxImageReads)
	}
	if q == nil {
		q = url.Values{}
	}
	q.Set("ref", named.String())
	resp, hint, err := r.c.registryRequest(r.ctx, r.client, reference.Domain(named), http.MethodGet, path, q, nil, nil)
	if err != nil {
		return registryContent{}, r.readError(path, err, hint)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, registryReadLimit+1))
	if err != nil {
		return registryContent{}, err
	}
	if len(data) > registryReadLimit {
		return registryContent{}, fmt.Errorf("%s is more than %d bytes", named, registryReadLimit)
	}
	mediaType, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	got := digest.Digest(resp.Header.Get("Docker-Content-Digest"))
	switch {
	case got == "":
		got = digest.FromBytes(data)
	case got.Validate() != nil || got.Algorithm().FromBytes(data) != got:
		return registryContent{}, fmt.Errorf("the engine's answer for %s does not match its digest %s", named, got)
	}
	if d, ok := named.(reference.Digested); ok && d.Digest() != got {
		return registryContent{}, fmt.Errorf("the engine answered %s for %s", got, named)
	}
	return registryContent{mediaType: strings.TrimSpace(mediaType), digest: got, data: data}, nil
}

// readError is the registry's refusal in its own words (`<ref>: not found`,
// as buildx prints it), the login hint when it may be for want of one; or,
// from an engine that does not serve the reads, what to do.
func (r *registryReader) readError(path string, err error, hint string) error {
	var api *engine.APIError
	if !errors.As(err, &api) {
		return withAuthHint(err, hint)
	}
	if api.Status == http.StatusNotImplemented || api.Status == http.StatusNotFound && api.Message == "page not found" ||
		api.Status == http.StatusForbidden && strings.Contains(api.Message, "engine's own routes are unavailable") {
		return fmt.Errorf("micropod docker: `docker buildx imagetools` reads registries through the Micropod engine, "+
			"and the engine at %s does not serve those reads (GET %s): update Micropod, or address the Micropod engine "+
			"(`docker context use micropod`, or unset DOCKER_HOST)", r.client.Host(), path)
	}
	msg := api.Message
	if hinted, ok := withAuthHint(err, hint).(*hintedError); ok {
		msg += "\n" + hinted.hint
	}
	return errors.New(msg)
}

// manifest reads a manifest or index of the repository by digest.
func (r *registryReader) manifest(d digest.Digest) (registryContent, error) {
	named, err := reference.WithDigest(r.repo, d)
	if err != nil {
		return registryContent{}, err
	}
	return r.read(registryManifestPath, named, nil)
}

// blob reads a blob of the repository (a config, an attestation's
// statement) by its descriptor.
func (r *registryReader) blob(desc ocispec.Descriptor) ([]byte, error) {
	if desc.Size <= 0 || desc.Size > registryReadLimit {
		return nil, &readLimitError{digest: desc.Digest, size: desc.Size}
	}
	if data, ok := r.blobs[desc.Digest]; ok {
		return data, nil
	}
	named, err := reference.WithDigest(r.repo, desc.Digest)
	if err != nil {
		return nil, err
	}
	content, err := r.read(registryBlobPath, named, url.Values{"size": {strconv.FormatInt(desc.Size, 10)}})
	if err != nil {
		return nil, err
	}
	if r.blobs == nil {
		r.blobs = map[digest.Digest][]byte{}
	}
	r.blobs[desc.Digest] = content.data
	return content.data, nil
}

// readLimitError is a blob larger than the engine reads.
type readLimitError struct {
	digest digest.Digest
	size   int64
}

func (e *readLimitError) Error() string {
	return fmt.Sprintf("micropod docker: %s is %d bytes; the engine reads registry blobs of 1 to %d bytes",
		e.digest, e.size, registryReadLimit)
}

func isManifestType(mediaType string) bool {
	return mediaType == ocispec.MediaTypeImageManifest || mediaType == mediaTypeDockerManifest
}

func isIndexType(mediaType string) bool {
	return mediaType == ocispec.MediaTypeImageIndex || mediaType == mediaTypeDockerList
}

// printImage is buildx's default output: the name, media type and digest,
// and an index's manifests with their platforms and, for an attestation,
// its annotations (buildx prints them in a map's order; here sorted).
func printImage(out io.Writer, named reference.Named, root registryContent, index ocispec.Index) error {
	w := tabwriter.NewWriter(out, 0, 0, 1, ' ', 0)
	fmt.Fprintf(w, "Name:\t%s\n", named)
	fmt.Fprintf(w, "MediaType:\t%s\n", root.mediaType)
	fmt.Fprintf(w, "Digest:\t%s\n", root.digest)
	_ = w.Flush()
	if !isIndexType(root.mediaType) {
		return nil
	}
	const pfx = "  "
	w = tabwriter.NewWriter(out, 0, 0, 1, ' ', 0)
	fmt.Fprintf(w, "\t\n")
	fmt.Fprintf(w, "Manifests:\t\n")
	_ = w.Flush()
	w = tabwriter.NewWriter(out, 0, 0, 1, ' ', 0)
	for i, m := range index.Manifests {
		if i != 0 {
			fmt.Fprintf(w, "\t\n")
		}
		name := named.String()
		if ref, err := reference.WithDigest(named, m.Digest); err == nil {
			name = ref.String()
		}
		fmt.Fprintf(w, "%sName:\t%s\n", pfx, name)
		fmt.Fprintf(w, "%sMediaType:\t%s\n", pfx, m.MediaType)
		p := m.Platform
		if p == nil {
			continue
		}
		fmt.Fprintf(w, "%sPlatform:\t%s\n", pfx, platforms.Format(*p))
		if p.OSVersion != "" {
			fmt.Fprintf(w, "%sOSVersion:\t%s\n", pfx, p.OSVersion)
		}
		if len(p.OSFeatures) > 0 {
			fmt.Fprintf(w, "%sOSFeatures:\t%s\n", pfx, strings.Join(p.OSFeatures, ", "))
		}
		if len(m.URLs) > 0 {
			fmt.Fprintf(w, "%sURLs:\t%s\n", pfx, strings.Join(m.URLs, ", "))
		}
		if len(m.Annotations) > 0 {
			fmt.Fprintf(w, "%sAnnotations:\t\n", pfx)
			_ = w.Flush()
			w2 := tabwriter.NewWriter(out, 0, 0, 1, ' ', 0)
			for _, k := range slices.Sorted(maps.Keys(m.Annotations)) {
				fmt.Fprintf(w2, "%s%s:\t%s\n", pfx+pfx, k, m.Annotations[k])
			}
			_ = w2.Flush()
		}
	}
	return w.Flush()
}

// manifestOf is a template's .Manifest: a single manifest's descriptor, an
// index's descriptor with its entries, nil for anything else, as buildx
// gives them.
func manifestOf(root registryContent, index ocispec.Index) any {
	switch {
	case isManifestType(root.mediaType):
		return ocispec.Descriptor{MediaType: root.mediaType, Digest: root.digest, Size: int64(len(root.data))}
	case isIndexType(root.mediaType):
		return struct {
			SchemaVersion int                  `json:"schemaVersion"`
			MediaType     string               `json:"mediaType,omitempty"`
			Digest        digest.Digest        `json:"digest"`
			Size          int64                `json:"size"`
			Manifests     []ocispec.Descriptor `json:"manifests"`
			Annotations   map[string]string    `json:"annotations,omitempty"`
		}{index.SchemaVersion, index.MediaType, root.digest, int64(len(root.data)), index.Manifests, index.Annotations}
	}
	return nil
}

// imagetoolsInput is what a --format template reads: buildx's tplInput, or
// its tplInputs for an image of more than one platform. .Image, .SBOM and
// .Provenance read the image's manifests, configs and attestations from the
// registry when a template first asks for them, so `{{.Manifest.Digest}}`
// reads nothing more than the index.
type imagetoolsInput struct {
	Name     string
	Manifest any

	load *imageLoad
}

// Image is the image's config, or a map of them by platform for more than
// one platform.
func (in imagetoolsInput) Image() (any, error) {
	if err := in.load.run(); err != nil {
		return nil, err
	}
	if len(in.load.platforms) > 1 {
		return in.load.configs, nil
	}
	var image *ocispec.Image
	for _, v := range in.load.configs {
		image = v
	}
	return image, nil
}

// Provenance is the SLSA provenance attestation's predicate, by platform
// for more than one platform.
func (in imagetoolsInput) Provenance() (any, error) {
	if err := in.load.run(); err != nil {
		return nil, err
	}
	all, err := in.load.provenance()
	if len(in.load.platforms) > 1 {
		return all, err
	}
	// One platform: buildx gives an empty stub for an attestation it could
	// not read; one larger than the engine reads is said, not left out.
	if limit := (*readLimitError)(nil); errors.As(err, &limit) {
		return nil, err
	}
	if err != nil {
		return provenanceStub{}, nil
	}
	for _, v := range all {
		return v, nil
	}
	return provenanceStub{}, nil
}

// SBOM is the SPDX attestations' predicates, by platform for more than one
// platform.
func (in imagetoolsInput) SBOM() (any, error) {
	if err := in.load.run(); err != nil {
		return nil, err
	}
	all, err := in.load.sbom()
	if len(in.load.platforms) > 1 {
		return all, err
	}
	if limit := (*readLimitError)(nil); errors.As(err, &limit) {
		return nil, err
	}
	if err != nil {
		return sbomStub{}, nil
	}
	for _, v := range all {
		return v, nil
	}
	return sbomStub{}, nil
}

// MarshalJSON is buildx's `{{json .}}`: the name, the manifest and the
// image (or images).
func (in imagetoolsInput) MarshalJSON() ([]byte, error) {
	image, err := in.Image()
	if err != nil {
		return nil, err
	}
	out := struct {
		Name     string `json:"name,omitempty"`
		Manifest any    `json:"manifest,omitempty"`
		Image    any    `json:"image,omitempty"`
	}{Name: in.Name, Manifest: in.Manifest}
	switch v := image.(type) {
	case *ocispec.Image:
		if v != nil {
			out.Image = v
		}
	case map[string]*ocispec.Image:
		if len(v) > 0 {
			out.Image = v
		}
	}
	return json.Marshal(out)
}

type sbomStub struct {
	SPDX            any   `json:",omitempty"`
	AdditionalSPDXs []any `json:",omitempty"`
}

type provenanceStub struct {
	SLSA any `json:",omitempty"`
}

// imageLoad is buildx's loader: every manifest the root reaches, which of
// them is the image of each platform and which attestations are about it,
// and each image's config.
type imageLoad struct {
	r    *registryReader
	root registryContent

	done      bool
	err       error
	manifests map[digest.Digest]ocispec.Manifest
	indexes   map[digest.Digest]bool            // walked already
	images    map[string]digest.Digest          // platform -> image manifest
	refs      map[digest.Digest][]digest.Digest // image manifest -> its attestation manifests
	platforms []string
	configs   map[string]*ocispec.Image
}

func (l *imageLoad) run() error {
	if l.done {
		return l.err
	}
	l.done = true
	l.manifests = map[digest.Digest]ocispec.Manifest{}
	l.images = map[string]digest.Digest{}
	l.refs = map[digest.Digest][]digest.Digest{}
	l.indexes = map[digest.Digest]bool{}
	root := ocispec.Descriptor{MediaType: l.root.mediaType, Digest: l.root.digest, Size: int64(len(l.root.data))}
	if l.err = l.walk(root, l.root.data, 0); l.err != nil {
		return l.err
	}
	l.platforms = slices.Sorted(maps.Keys(l.images))
	if len(l.platforms) > 0 {
		l.configs = map[string]*ocispec.Image{}
	}
	for _, p := range l.platforms {
		var image *ocispec.Image
		data, err := l.r.blob(l.manifests[l.images[p]].Config)
		if err == nil {
			err = json.Unmarshal(data, &image)
		}
		if err != nil {
			l.err = err
			return err
		}
		l.configs[p] = image
	}
	return nil
}

// walk reads what desc names (data, when the caller has it) and what it
// reaches, depth indexes down. Each manifest is read once and each index
// walked once, however many entries name it (buildx keeps what it fetched
// too): an index of many copies of an index of many copies costs a read
// each, not their product.
func (l *imageLoad) walk(desc ocispec.Descriptor, data []byte, depth int) error {
	switch {
	case isManifestType(desc.MediaType):
		m, ok := l.manifests[desc.Digest]
		if !ok {
			if data == nil {
				content, err := l.r.manifest(desc.Digest)
				if err != nil {
					return err
				}
				data = content.data
			}
			if err := json.Unmarshal(data, &m); err != nil {
				return err
			}
			l.manifests[desc.Digest] = m
		}
		for _, key := range attestationReferences {
			if ref, ok := desc.Annotations[key]; ok {
				d, err := digest.Parse(ref)
				if err != nil {
					return err
				}
				if !slices.Contains(l.refs[d], desc.Digest) {
					l.refs[d] = append(l.refs[d], desc.Digest)
				}
				return nil
			}
		}
		p := desc.Platform
		if p == nil {
			config, err := l.r.blob(m.Config)
			if err != nil {
				return err
			}
			var image ocispec.Image
			if err := json.Unmarshal(config, &image); err != nil {
				return err
			}
			p = &ocispec.Platform{OS: image.OS, Architecture: image.Architecture, Variant: image.Variant}
		}
		l.images[platforms.Format(platforms.Normalize(*p))] = desc.Digest
	case isIndexType(desc.MediaType):
		if l.indexes[desc.Digest] {
			return nil
		}
		l.indexes[desc.Digest] = true
		if depth >= maxIndexDepth {
			return fmt.Errorf("micropod docker: the image nests indexes more than %d deep; imagetools reads no deeper",
				maxIndexDepth)
		}
		if data == nil {
			content, err := l.r.manifest(desc.Digest)
			if err != nil {
				return err
			}
			data = content.data
		}
		var index ocispec.Index
		if err := json.Unmarshal(data, &index); err != nil {
			return err
		}
		for _, child := range index.Manifests {
			if err := l.walk(child, nil, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

// statements gives each the predicate of each in-toto statement about the
// image of each platform whose predicate type matches: every one, or with
// first the first of each attestation manifest.
func (l *imageLoad) statements(match func(predicateType string) bool, first bool, each func(platform string, predicate any)) error {
	for _, p := range l.platforms {
		for _, ref := range l.refs[l.images[p]] {
			m, ok := l.manifests[ref]
			if !ok {
				return fmt.Errorf("referenced image %s not found", ref)
			}
			for _, layer := range m.Layers {
				if layer.MediaType != mediaTypeInToto && !inTotoDSSE.MatchString(layer.MediaType) ||
					!match(layer.Annotations["in-toto.io/predicate-type"]) {
					continue
				}
				data, err := l.r.blob(layer)
				if err != nil {
					return err
				}
				if inTotoDSSE.MatchString(layer.MediaType) {
					var envelope struct {
						Payload string `json:"payload"`
					}
					if err := json.Unmarshal(data, &envelope); err != nil {
						return err
					}
					if data, err = base64.StdEncoding.DecodeString(envelope.Payload); err != nil {
						return err
					}
				}
				var statement struct {
					Predicate any `json:"predicate"`
				}
				if err := json.Unmarshal(data, &statement); err != nil {
					return err
				}
				each(p, statement.Predicate)
				if first {
					break
				}
			}
		}
	}
	return nil
}

// provenance is the SLSA provenance of each platform that has one: the
// first statement of the last attestation manifest, as buildx takes it.
func (l *imageLoad) provenance() (map[string]provenanceStub, error) {
	out := map[string]provenanceStub{}
	err := l.statements(func(t string) bool { return strings.HasPrefix(t, predicateSLSA) }, true, func(p string, predicate any) {
		out[p] = provenanceStub{SLSA: predicate}
	})
	return out, err
}

// sbom is the SPDX documents of each platform that has any: the first, and
// the rest as additional ones.
func (l *imageLoad) sbom() (map[string]sbomStub, error) {
	out := map[string]sbomStub{}
	err := l.statements(func(t string) bool { return t == predicateSPDX }, false, func(p string, predicate any) {
		s, ok := out[p]
		if !ok {
			s.SPDX = predicate
		} else {
			s.AdditionalSPDXs = append(s.AdditionalSPDXs, predicate)
		}
		out[p] = s
	})
	return out, err
}
