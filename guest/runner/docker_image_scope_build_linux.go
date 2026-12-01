package main

import (
	"context"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/distribution/reference"
	control "github.com/moby/buildkit/api/services/control"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
)

// A job family's builds (docker_image_scope_linux.go).
//
// BuildKit's image exporter writes the names a build gives straight into
// the machine's image store, so the build's names are the family's own
// before the build starts: each name of an image exporter that stores
// (moby, as dockerImageExporter made it, or image) becomes the family's
// record name. A pushing exporter is split in two: one that only pushes,
// under the names the build gave (the registry's names), and one that only
// stores, under the family's own. Those exporters are all a family's build
// runs: buildkitd's other way to an exporter, the client's session
// (EnableSessionExporter), is refused (refuseFamilySolve), and an image
// exporter named "*" (the build result's names) is no image name.
//
// BuildKit resolves a FROM at the registry and, when the registry has no
// such image, by the same name in the machine's store. A family's own
// image is under another name there, so a native build of the family gets
// a named context (context:<name>=docker-image://<own record>) for each tag
// the family has of its own, unless the build names that context itself:
// FROM app:ci after the family built app:ci is the family's app:ci.

// maxOwnBuildContexts bounds the named contexts one build is given.
const maxOwnBuildContexts = 256

// buildExporterImageNames is the attribute an image exporter names its
// images by (comma-separated).
const buildExporterImageNames = "name"

// scopeBuildExports applies the family's names to req's exporters and, for a
// native build, its own tags as named contexts. tags (the names a single
// moby exporter stores, for finishLocalLoad) come back as the records they
// are stored as.
func (s dockerBuildSolver) scopeBuildExports(ctx context.Context, req *control.SolveRequest, tags []string, native bool) ([]string, error) {
	sc := s.scope
	if !sc.family() {
		return tags, nil
	}
	// BuildKit's client (v0.13 on) sends its first exporter twice, in the
	// list and in the deprecated pair, and buildkitd reads the pair only
	// when the list is empty. A family's exporters are the list: the pair
	// joins it when the list is empty, and goes.
	if len(req.Exporters) == 0 && req.ExporterDeprecated != "" {
		req.Exporters = []*control.Exporter{{Type: req.ExporterDeprecated, Attrs: req.ExporterAttrsDeprecated}}
	}
	req.ExporterDeprecated, req.ExporterAttrsDeprecated = "", nil
	var pushes []*control.Exporter
	for _, exporter := range req.Exporters {
		if exporter == nil || exporter.Type != "image" {
			continue
		}
		push, err := sc.scopeImageExporter(exporter.Attrs)
		if err != nil {
			return nil, err
		}
		if push != nil {
			pushes = append(pushes, &control.Exporter{Type: "image", Attrs: push})
		}
	}
	req.Exporters = append(req.Exporters, pushes...)
	if sc.own && tags != nil {
		own := make([]string, 0, len(tags))
		for _, tag := range tags {
			named, err := reference.ParseNormalizedNamed(tag)
			if err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "invalid build image tag %q", tag)
			}
			name, err := sc.imageWriteName(named)
			if err != nil {
				return nil, status.Error(codes.InvalidArgument, err.Error())
			}
			own = append(own, name)
		}
		tags = own
	}
	if sc.own && native {
		if err := s.ownBuildContexts(ctx, req); err != nil {
			return nil, err
		}
	}
	return tags, nil
}

// refuseFamilySolve refuses what a family's Solve may not ask of buildkitd,
// and drops the fields of it the engine does not know.
//
// With EnableSessionExporter, buildkitd asks the client's session which
// exporters to run (FindExporters) and runs them: names the engine never
// sees, since the session passes through it as bytes. Only Docker Build
// Cloud's driver sets it.
//
// A field this engine's BuildKit API (v0.26) does not know passes through
// gRPC as it came, so a later buildkitd would act on it unseen: of those, a
// family's request keeps only the ones buildkitd v0.34 reads that name no
// image (buildkitdSolveFields), and its exporters keep none.
func refuseFamilySolve(req *control.SolveRequest) error {
	if req.GetEnableSessionExporter() {
		return status.Error(codes.InvalidArgument, "a build on a job's Docker socket names its images in its request: "+
			"BuildKit's session exporter (EnableSessionExporter) is unavailable here")
	}
	req.ProtoReflect().SetUnknown(keepProtoFields(req.ProtoReflect().GetUnknown(), buildkitdSolveFields))
	for _, exporter := range req.GetExporters() {
		if exporter != nil {
			exporter.ProtoReflect().SetUnknown(nil)
		}
	}
	return nil
}

// buildkitdSolveFields are the SolveRequest fields buildkitd v0.34 reads and
// this engine's BuildKit API does not know: CompatibilityVersion (16, the
// cache export's format) and ProxyNetwork (17, a network policy).
var buildkitdSolveFields = map[protowire.Number]bool{16: true, 17: true}

// keepProtoFields is the encoded fields raw holds whose number keep has; a
// field that does not parse ends it.
func keepProtoFields(raw []byte, keep map[protowire.Number]bool) []byte {
	var kept []byte
	for len(raw) > 0 {
		num, typ, n := protowire.ConsumeTag(raw)
		if n < 0 {
			break
		}
		m := protowire.ConsumeFieldValue(num, typ, raw[n:])
		if m < 0 {
			break
		}
		if keep[num] {
			kept = append(kept, raw[:n+m]...)
		}
		raw = raw[n+m:]
	}
	return kept
}

// scopeImageExporter renames the images one image exporter stores to the
// family's own names; a family without names of its own (imageNames shared)
// only may not write the engine's. For an exporter that also pushes it
// returns the push-only exporter to add, and leaves attrs storing only.
func (sc imageScope) scopeImageExporter(attrs map[string]string) (map[string]string, error) {
	if strings.Contains(attrs["dangling-name-prefix"], privateImageDomain) {
		return nil, status.Error(codes.InvalidArgument, "names under "+privateImageDomain+" are the engine's own: give the image a name of yours")
	}
	if err := sc.ownDanglingName(attrs); err != nil {
		return nil, err
	}
	raw := attrs[buildExporterImageNames]
	if raw == "" {
		return nil, nil
	}
	if stored, err := strconv.ParseBool(attrs["store"]); err == nil && !stored {
		// Push only: the registry's names, and nothing in the store.
		for _, name := range strings.Split(raw, ",") {
			if named, err := reference.ParseNormalizedNamed(name); err == nil && reference.Domain(named) == privateImageDomain {
				return nil, status.Error(codes.InvalidArgument, "names under "+privateImageDomain+" are the engine's own: give the image a name of yours")
			}
		}
		return nil, nil
	}
	var originals, own []string
	for _, name := range strings.Split(raw, ",") {
		if name == "" {
			continue
		}
		named, err := reference.ParseNormalizedNamed(name)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid build image tag %q", name)
		}
		if _, digested := named.(reference.Digested); !digested {
			named = reference.TagNameOnly(named)
		}
		record, err := sc.imageWriteName(named)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		originals, own = append(originals, named.String()), append(own, record)
	}
	if !sc.own || len(own) == 0 {
		return nil, nil
	}
	attrs[buildExporterImageNames] = strings.Join(own, ",")
	pushes, _ := strconv.ParseBool(attrs["push"])
	if !pushes {
		return nil, nil
	}
	push := maps.Clone(attrs)
	push[buildExporterImageNames] = strings.Join(originals, ",")
	push["store"], push["unpack"] = "false", "false"
	attrs["push"] = "false"
	return push, nil
}

// ownDanglingName makes the name an image exporter that stores gives an
// image it names nothing for (<dangling-name-prefix>@<digest>: the default
// builder's moby-dangling, what `docker build` with no -t stores) the
// family's own, as its tags are. As the machine's name, a family's untagged
// build was listed to every family and found by its ID.
func (sc imageScope) ownDanglingName(attrs map[string]string) error {
	prefix := attrs["dangling-name-prefix"]
	if !sc.own || prefix == "" {
		return nil
	}
	if stored, err := strconv.ParseBool(attrs["store"]); err == nil && !stored {
		return nil
	}
	named, err := reference.ParseNormalizedNamed(prefix)
	if err != nil || !reference.IsNameOnly(named) {
		return status.Errorf(codes.InvalidArgument, "invalid dangling-name-prefix %q: give a repository name", prefix)
	}
	own, err := sc.privateImageName(named)
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	attrs["dangling-name-prefix"] = own
	return nil
}

// ownBuildContexts gives a native build of the family a named context for
// each tag the family has of its own (by the name a Dockerfile writes it:
// familiar, without :latest), unless the build names that context itself.
func (s dockerBuildSolver) ownBuildContexts(ctx context.Context, req *control.SolveRequest) error {
	own, err := s.node.ownImageTags(ctx, s.scope)
	if err != nil {
		return status.Errorf(codes.Unavailable, "list this job's own images: %v", err)
	}
	names := slices.Collect(maps.Keys(own))
	sort.Strings(names)
	added := 0
	for _, name := range names {
		if added == maxOwnBuildContexts {
			break
		}
		named, err := reference.ParseNormalizedNamed(name)
		if err != nil {
			continue
		}
		key := "context:" + strings.TrimSuffix(reference.FamiliarString(named), ":latest")
		if _, set := req.FrontendAttrs[key]; set {
			continue
		}
		if req.FrontendAttrs == nil {
			req.FrontendAttrs = map[string]string{}
		}
		req.FrontendAttrs[key] = "docker-image://" + own[name]
		added++
	}
	return nil
}

// publicExporterResponse names the build's images in its answer as the
// family knows them (image.name, which Buildx records as the build's names).
func (sc imageScope) publicExporterResponse(response map[string]string) {
	raw, ok := response["image.name"]
	if !ok || !strings.Contains(raw, privateImageDomain) {
		return
	}
	var names []string
	for _, name := range strings.Split(raw, ",") {
		public, kind := sc.publicImageName(name)
		if kind == hiddenImageName {
			continue
		}
		if !slices.Contains(names, public) {
			names = append(names, public)
		}
	}
	response["image.name"] = strings.Join(names, ",")
}
