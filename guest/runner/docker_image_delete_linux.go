package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	images "github.com/containerd/containerd/api/services/images/v1"
	"github.com/containerd/containerd/api/types"
	"github.com/distribution/reference"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type imageMetadataClient interface {
	Create(context.Context, *images.CreateImageRequest, ...grpc.CallOption) (*images.CreateImageResponse, error)
	Update(context.Context, *images.UpdateImageRequest, ...grpc.CallOption) (*images.UpdateImageResponse, error)
	Get(context.Context, *images.GetImageRequest, ...grpc.CallOption) (*images.GetImageResponse, error)
	List(context.Context, *images.ListImagesRequest, ...grpc.CallOption) (*images.ListImagesResponse, error)
	Delete(context.Context, *images.DeleteImageRequest, ...grpc.CallOption) (*emptypb.Empty, error)
}

var possibleImageID = regexp.MustCompile(`^(sha256:)?[0-9a-f]{1,64}$`)

func namedImageTag(raw string) (reference.Named, error) {
	if strings.Contains(raw, "@") || possibleImageID.MatchString(raw) {
		return nil, fail(501, "image removal requires a repository tag")
	}
	name, err := reference.ParseNormalizedNamed(raw)
	if err != nil {
		return nil, fail(400, "invalid image name")
	}
	return reference.TagNameOnly(name), nil
}

func bareHexImageTag(raw string) reference.Named {
	if len(raw) >= 64 || strings.HasPrefix(raw, "sha256:") || !possibleImageID.MatchString(raw) {
		return nil
	}
	tag, _ := namedImageTag(raw + ":latest")
	return tag
}

func imageMetadataContext(ctx context.Context) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "containerd-namespace", dockerRuntimeNamespace)
}

func (n node) dockerImageStatus(ctx context.Context, ref string, verbose bool) (*cri.ImageStatusResponse, error) {
	if tag := bareHexImageTag(ref); tag != nil {
		return n.dockerBareHexImageStatus(ctx, ref, tag.String(), verbose)
	}
	if possibleImageID.MatchString(ref) {
		return n.dockerImageIDStatus(ctx, ref, verbose)
	}
	if strings.Contains(ref, "@") {
		if name, err := reference.ParseNormalizedNamed(ref); err == nil {
			if digested, ok := name.(reference.Canonical); ok {
				return n.dockerDigestImageStatus(ctx, ref, digested, verbose)
			}
		}
	}
	img, err := n.images.ImageStatus(ctx, &cri.ImageStatusRequest{Image: &cri.ImageSpec{Image: ref}, Verbose: verbose})
	if err != nil || img.GetImage() == nil {
		return img, err
	}
	if tag, err := namedImageTag(ref); err == nil {
		// CRI indexes image changes from asynchronous containerd events.
		// Confirm a cached tag still exists before reporting it or recording a container.
		_, err := n.imageStore.Get(imageMetadataContext(ctx), &images.GetImageRequest{Name: tag.String()})
		if status.Code(err) == codes.NotFound {
			return &cri.ImageStatusResponse{}, nil
		}
		if err != nil {
			return nil, fmt.Errorf("verify image tag: %w", err)
		}
	}
	return img, nil
}

func (n node) dockerBareHexImageStatus(ctx context.Context, raw, tag string, verbose bool) (*cri.ImageStatusResponse, error) {
	req := &cri.ImageStatusRequest{Image: &cri.ImageSpec{Image: tag}, Verbose: verbose}
	_, err := n.imageStore.Get(imageMetadataContext(ctx), &images.GetImageRequest{Name: tag})
	if err == nil {
		return n.images.ImageStatus(ctx, req)
	}
	if status.Code(err) != codes.NotFound {
		return nil, fmt.Errorf("verify image tag: %w", err)
	}

	// Resolve the ID against authoritative metadata before asking for cached
	// details. CRI can still remember a removed hex tag or config-ID record.
	img, err := n.dockerImageIDStatus(ctx, raw, verbose)
	if err == nil && img.GetImage() != nil {
		img.Image.RepoTags = slices.DeleteFunc(img.Image.RepoTags, func(name string) bool { return name == tag })
	}
	return img, err
}

func (s *dockerEngine) deleteImage(w http.ResponseWriter, r *http.Request, name string) error {
	q := r.URL.Query()
	if q.Has("platform") || q.Has("platforms") {
		return fail(501, "platform-specific image deletion is unavailable")
	}
	force := false
	if raw := q.Get("force"); raw != "" {
		var err error
		force, err = strconv.ParseBool(raw)
		if err != nil {
			return fail(400, "invalid image force flag")
		}
	}
	lockCtx, lockSpan := lifecycleStep(r.Context(), "image.drop_lock")
	release, err := s.dropImageNames(lockCtx, "rmi "+name)
	endStep(lockSpan, err)
	if err != nil {
		return err
	}
	defer release()
	// A job family removes its own name of a tag when it has one; another
	// family's names are not there for it (docker_image_scope_linux.go).
	name, sc, err := s.resolveImageRef(r.Context(), name)
	if err != nil {
		return err
	}
	if ref, err := reference.ParseNormalizedNamed(name); err == nil {
		if canonical, ok := ref.(reference.Canonical); ok {
			digCtx, digSpan := lifecycleStep(r.Context(), "image.delete_digest")
			removed, err := s.removeImageDigest(digCtx, canonical, force, sc)
			endStep(digSpan, err)
			if err != nil {
				return err
			}
			writeJSON(w, http.StatusOK, removed)
			return nil
		}
	}
	if err := s.refuseMachineTagRemoval(r.Context(), sc, name); err != nil {
		return err
	}
	// A family's own name: when it was the image's last, the image goes with
	// it, as Docker's rmi of an image's last tag deletes the image
	// (dropUnnamedImageID). The machine's tag (a record of no family's):
	// when it was the last of its repository, its repository's digest names
	// go too, and the image with them when nothing else names or holds it
	// (releaseMachineTag).
	var own, machineTag, preloadedTag *images.Image
	var ownID, machineID string
	if key := imageRecordKey(name); sc.family() && key == sc.key || key == "" {
		if tag, err := namedImageTag(name); err == nil {
			if got, err := s.node.imageStore.Get(imageMetadataContext(r.Context()), &images.GetImageRequest{Name: tag.String()}); err == nil {
				id := s.node.imageIDOfRecord(r.Context(), tag.String())
				preloadedTag = got.GetImage()
				if key == "" {
					machineTag, machineID = preloadedTag, id
				} else {
					own, ownID = preloadedTag, id
				}
			}
		}
	}
	tagCtx, tagSpan := lifecycleStep(r.Context(), "image.delete_tag")
	untagged, err := s.removeImageTagPreloaded(tagCtx, name, sc.familiarImageName(name), force, preloadedTag)
	endStep(tagSpan, err)
	var problem apiError
	if possibleImageID.MatchString(name) && errors.As(err, &problem) && problem.code == http.StatusNotImplemented {
		if err := s.refuseForeignImageIDRemoval(r.Context(), sc, name); err != nil {
			return err
		}
		idCtx, idSpan := lifecycleStep(r.Context(), "image.delete_id")
		removed, err := s.removeUnusedImageID(idCtx, name, force)
		endStep(idSpan, err)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, removed)
		return nil
	}
	if err != nil {
		return err
	}
	removed := []map[string]string{{"Untagged": sc.familiarImageName(untagged)}}
	if own != nil && ownID != "" {
		if dropped, err := s.dropUnnamedImageID(r.Context(), ownID, goneImageNames(own)); err != nil {
			log.Printf("rmi %s: keep image %s: %v", sc.familiarImageName(untagged), ownID, err)
		} else if dropped {
			removed = append(removed, map[string]string{"Deleted": ownID})
		}
	}
	if machineTag != nil && machineID != "" {
		relCtx, relSpan := lifecycleStep(r.Context(), "image.release_machine_tag")
		removed = append(removed, s.releaseMachineTag(relCtx, machineTag, machineID)...)
		endStep(relSpan, nil)
	}
	writeJSON(w, 200, removed)
	return nil
}

// releaseMachineTag finishes the rmi of tag, the machine's, as dockerd's
// does (docker 29.10.1, either image store; checked with its CLI): when no
// other tag of tag's repository names the image, the repository's digest
// names go too (CRI writes repo@digest beside each tag it pulls), and when
// no other name is left the image goes: its config-ID record id, which is
// all that kept it. A digest name, as more than one tag, never kept an
// image from dockerd's rmi of its last tag. Answered as dockerd answers: an
// Untagged for each digest name and Deleted for the image, except under
// --force while a container holds the image, which dockerd answers with the
// tag's Untagged alone and the image stays, untagged (dropUnnamedImageID
// keeps it). Another repository's name, a family's, or one that cannot be
// checked keeps the image, as anything held by a retention label or pinned.
func (s *dockerEngine) releaseMachineTag(ctx context.Context, tag *images.Image, id string) []map[string]string {
	named, err := reference.ParseNormalizedNamed(tag.GetName())
	if err != nil {
		return nil
	}
	target := tag.GetTarget()
	storeCtx := imageMetadataContext(ctx)
	// The image's config-ID record. It targets the index CRI indexed last,
	// which for builds that differ only in their provenance (an index each
	// for one config) need not be this tag's.
	record, err := s.node.findDockerImageID(storeCtx, id)
	if err != nil || record == nil {
		// Without its config-ID record, the digest names may be all that
		// keeps the image a container holds: they stay.
		return nil
	}
	refs, err := s.node.imageIDTargetRecords(storeCtx, target.GetDigest())
	if err != nil {
		log.Printf("rmi %s: keep its digest names and image %s: %v", reference.FamiliarString(named), id, err)
		return nil
	}
	var digests []*images.Image
	others := false
	for _, ref := range refs {
		name := ref.GetName()
		if name == id {
			continue
		}
		if tagged, err := namedImageTag(name); err == nil && tagged.String() == name {
			if tagged.Name() == named.Name() {
				return nil // another tag of the repository: dockerd untags only
			}
			others = true
			continue
		}
		if alias, ok := immutableImageIDAlias(name, target.GetDigest()); ok && alias.Name() == named.Name() {
			digests = append(digests, ref)
			continue
		}
		others = true
	}
	// So is another tag of the repository that runs the image through
	// another index. Reuse the already-loaded config-ID record to avoid a
	// duplicate imageStore.Get under the exclusive drop lock.
	if other, err := s.anotherTagRunsWithRecord(ctx, id, tag.GetName(), named.Name(), record); err != nil {
		log.Printf("rmi %s: keep its digest names and image %s: %v", reference.FamiliarString(named), id, err)
		return nil
	} else if other {
		return nil
	}
	s.mu.Lock()
	held := false
	for _, c := range s.containers {
		held = held || c.ImageID == id
	}
	s.mu.Unlock()
	slices.SortFunc(digests, func(a, b *images.Image) int { return strings.Compare(a.GetName(), b.GetName()) })
	var removed []map[string]string
	gone := goneImageNames(tag)
	for _, ref := range digests {
		if err := s.node.deleteImageIDRecord(storeCtx, ref.GetName(), ref.GetTarget()); err != nil {
			log.Printf("rmi %s: keep %s and image %s: %v", reference.FamiliarString(named), ref.GetName(), id, err)
			return removed
		}
		gone = append(gone, ref.GetName())
		if !held {
			alias, _ := immutableImageIDAlias(ref.GetName(), target.GetDigest())
			removed = append(removed, map[string]string{"Untagged": reference.FamiliarString(alias)})
		}
	}
	if others || held {
		return removed
	}
	if dropped, err := s.dropUnnamedImageID(ctx, id, gone); err != nil {
		log.Printf("rmi %s: keep image %s: %v", reference.FamiliarString(named), id, err)
	} else if dropped {
		removed = append(removed, map[string]string{"Deleted": id})
		osDiskReclaim.noteFreed(osDiskReclaimTrigger)
	}
	return removed
}

// A job family whose names are its own removes only the names it gave
// (docker_image_scope_linux.go). The machine's names are what trusted jobs
// run: removing golang:1, or an image only an operator loaded, would have
// the agent's next create miss it and pull the name from its registry,
// whoever owns that repository. So a family's removal of a tag of the
// machine's, of the machine's image by digest, or by ID while the machine
// names it, is a conflict (409) and removes nothing.
func machineImageConflict(name string) error {
	return fail(http.StatusConflict, "conflict: unable to remove "+name+
		": it is the machine's image, and a job's socket removes only the image names the job gave")
}

// refuseMachineTagRemoval refuses a family's removal of raw (as resolved:
// its own record when it has one) when raw is a tag the machine has.
func (s *dockerEngine) refuseMachineTagRemoval(ctx context.Context, sc imageScope, raw string) error {
	if !sc.family() || !sc.own {
		return nil
	}
	tag := bareHexImageTag(raw)
	if tag == nil {
		var err error
		if tag, err = namedImageTag(raw); err != nil {
			return nil // not a tag: an ID is refuseForeignImageIDRemoval's
		}
	}
	if imageRecordKey(tag.String()) != "" {
		return nil // a record of the engine's names: the family's own (resolveImageRef refused another's)
	}
	_, err := s.node.imageStore.Get(imageMetadataContext(ctx), &images.GetImageRequest{Name: tag.String()})
	switch {
	case status.Code(err) == codes.NotFound:
		return nil
	case err != nil:
		return fmt.Errorf("read image tag: %w", err)
	}
	return machineImageConflict(reference.FamiliarString(tag))
}

// refuseForeignImageIDRemoval refuses a family's removal of an image by ID
// while a name that is not the family's own names it: the machine's (when
// the family's names are its own) or another family's.
func (s *dockerEngine) refuseForeignImageIDRemoval(ctx context.Context, sc imageScope, raw string) error {
	if !sc.family() {
		return nil
	}
	storeCtx := imageMetadataContext(ctx)
	idRecord, err := s.node.findDockerImageID(storeCtx, raw)
	if err != nil || idRecord == nil {
		return nil // removeUnusedImageID answers it
	}
	records, err := s.node.imageIDTargetRecords(storeCtx, idRecord.GetTarget().GetDigest())
	if err != nil {
		return err
	}
	for _, record := range records {
		name := record.GetName()
		switch key := imageRecordKey(name); {
		case fullDockerImageID(name) || key == sc.key:
		case key == "" && sc.own:
			return machineImageConflict(raw)
		case key != "":
			return fail(http.StatusConflict, "conflict: unable to remove "+raw+": the image has names that are not this job's")
		}
	}
	return nil
}

// The caller holds the image lock alone (a drop) while selecting between a
// named tag and an ID.
func (s *dockerEngine) removeImageTag(ctx context.Context, raw string, force bool) (string, error) {
	return s.removeImageTagAs(ctx, raw, "", force)
}

// removeImageTagAs is removeImageTag with the name the request gave for raw
// (shown), which a refusal names; "" for raw's own familiar name.
func (s *dockerEngine) removeImageTagAs(ctx context.Context, raw, shown string, force bool) (string, error) {
	return s.removeImageTagPreloaded(ctx, raw, shown, force, nil)
}

// removeImageTagPreloaded is removeImageTagAs reusing an already-fetched image
// record (when its name matches the parsed tag) under the exclusive drop lock
// to avoid a redundant imageStore.Get RPC.
func (s *dockerEngine) removeImageTagPreloaded(ctx context.Context, raw, shown string, force bool, preloaded *images.Image) (string, error) {
	tag := bareHexImageTag(raw)
	bareHex := tag != nil
	if !bareHex {
		var err error
		tag, err = namedImageTag(raw)
		if err != nil {
			return "", err
		}
	}
	name := tag.String()
	storeCtx := imageMetadataContext(ctx)
	var img *images.Image
	if preloaded != nil && preloaded.GetName() == name {
		img = preloaded
	} else {
		res, err := s.node.imageStore.Get(storeCtx, &images.GetImageRequest{Name: name})
		if status.Code(err) == codes.NotFound {
			if bareHex {
				return "", fail(http.StatusNotImplemented, "image removal requires a repository tag")
			}
			return "", fail(404, "No such image: "+reference.FamiliarString(tag))
		}
		if err != nil {
			return "", fmt.Errorf("read image tag: %w", err)
		}
		img = res.GetImage()
	}
	target := img.GetTarget()
	if target.GetDigest() == "" {
		return "", fmt.Errorf("missing target for image %q", name)
	}
	if img.GetLabels()["io.cri-containerd.pinned"] == "pinned" {
		return "", fail(409, "image is pinned by the worker")
	}
	if shown == "" {
		shown = reference.FamiliarString(tag)
	}
	if err := s.checkImageTagRemoval(ctx, name, target, shown, force); err != nil {
		return "", err
	}
	// Delete only this name. Other image records and content leases are left to containerd.
	_, err := s.node.imageStore.Delete(storeCtx, &images.DeleteImageRequest{Name: name, Target: target})
	if status.Code(err) == codes.NotFound {
		return "", fail(409, "image tag changed or disappeared during removal")
	}
	if err != nil {
		return "", fmt.Errorf("remove image tag: %w", err)
	}
	return reference.FamiliarString(tag), nil
}

// checkImageTagRemoval refuses the rmi of a tag that is the last name of an
// image a container holds: without --force as dockerd refuses it
// (imageInUseConflict), and even with it when the tag is all that keeps the
// image's content, which the container's diff, export and commit read (the
// image has no config-ID record: removeImageTag's untag would leave it to
// containerd's collector). Which image that is is decided for this tag
// alone (tagImageIDs): from CRI's config-ID record when it targets the tag's
// target, and otherwise from the target's own content and CRI's index of the
// name. Builds that differ only in their provenance publish an index each
// for one image, and CRI's one config-ID record targets the index it
// indexed last, so that record cannot say what an older tag's index runs;
// the index can. A container that holds another image decides nothing, and
// neither does one when the tag is not its image's last name.
func (s *dockerEngine) checkImageTagRemoval(ctx context.Context, name string, target *types.Descriptor, shown string, force bool) error {
	s.mu.Lock()
	held := make(map[string]string, len(s.containers))
	for _, c := range s.containers {
		held[c.ImageID] = c.ID
	}
	s.mu.Unlock()
	if len(held) == 0 {
		return nil
	}
	storeCtx := imageMetadataContext(ctx)
	digest := target.GetDigest()
	res, err := s.node.imageStore.List(storeCtx, &images.ListImagesRequest{
		Filters: []string{"target.digest==" + strconv.Quote(digest)},
	})
	if err != nil {
		return fmt.Errorf("list image references: %w", err)
	}
	refs := make(map[string]bool, len(res.GetImages()))
	for _, img := range res.GetImages() {
		if img.GetTarget().GetDigest() != digest || img.GetName() == name {
			continue
		}
		if tag, err := namedImageTag(img.GetName()); err == nil && tag.String() == img.GetName() {
			return nil // A different repository tag will keep this image available.
		}
		refs[img.GetName()] = true
	}
	ids, err := s.tagImageIDs(ctx, name, target, refs)
	if err != nil {
		return err
	}
	for _, id := range ids {
		c, ok := held[id]
		if !ok {
			continue
		}
		if other, err := s.anotherTagRuns(ctx, id, name, ""); err != nil {
			return err
		} else if other {
			continue // another tag names the image: dockerd untags only
		}
		record, err := s.node.findDockerImageID(storeCtx, id)
		if err != nil {
			return err
		}
		if record == nil {
			return fail(http.StatusConflict, fmt.Sprintf("conflict: unable to delete %s (cannot be forced) - "+
				"it is the last name of image %s, which container %s holds, and nothing else keeps that image",
				shown, shortImageID(id), shortImageID(c)))
		}
		if !force {
			return imageInUseConflict(shown, c, id)
		}
	}
	return nil
}

// tagImageIDs are the images the tag name, targeting target, may run: CRI's
// for the name when its config-ID record targets the same target (refs, the
// other records that do); otherwise the image the target's content runs, and
// CRI's for the name (its index may not yet have caught up with a retag).
func (s *dockerEngine) tagImageIDs(ctx context.Context, name string, target *types.Descriptor, refs map[string]bool) ([]string, error) {
	resolved, err := s.node.images.ImageStatus(ctx, &cri.ImageStatusRequest{Image: &cri.ImageSpec{Image: name}})
	if err != nil {
		return nil, fmt.Errorf("resolve image identity: %w", err)
	}
	runtimeID := resolved.GetImage().GetId()
	if fullDockerImageID(runtimeID) && refs[runtimeID] {
		return []string{runtimeID}, nil
	}
	var ids []string
	if id, err := s.node.runsOf(imageMetadataContext(ctx), target); err != nil {
		return nil, err
	} else if id != "" {
		ids = append(ids, id)
	}
	if fullDockerImageID(runtimeID) && !slices.Contains(ids, runtimeID) {
		ids = append(ids, runtimeID)
	}
	return ids, nil
}

// runsOf is the image target's content runs (targetConfigID), "" when the
// content is not here or cannot be verified.
func (n node) runsOf(ctx context.Context, target *types.Descriptor) (string, error) {
	if n.content == nil {
		return "", nil
	}
	id, err := n.targetConfigID(ctx, target)
	var problem apiError
	if errors.As(err, &problem) {
		return "", nil
	}
	if err != nil || !fullDockerImageID(id) {
		return "", err
	}
	return id, nil
}

// anotherTagRuns reports whether a tag other than name (of repository, when
// that is not "") runs the image id: a name CRI's index gives the image
// (every record that runs it) that the store still has, whose target is the
// image's config-ID record's or runs id by its content.
func (s *dockerEngine) anotherTagRuns(ctx context.Context, id, name, repository string) (bool, error) {
	return s.anotherTagRunsWithRecord(ctx, id, name, repository, nil)
}

func (s *dockerEngine) anotherTagRunsWithRecord(ctx context.Context, id, name, repository string, record *images.Image) (bool, error) {
	st, err := s.node.images.ImageStatus(ctx, &cri.ImageStatusRequest{Image: &cri.ImageSpec{Image: id}})
	if err != nil {
		return false, fmt.Errorf("read the image's names: %w", err)
	}
	if st.GetImage().GetId() != id {
		return false, nil
	}
	storeCtx := imageMetadataContext(ctx)
	if record == nil {
		record, err = s.node.findDockerImageID(storeCtx, id)
		if err != nil {
			return false, err
		}
	}
	for _, other := range st.GetImage().GetRepoTags() {
		if other == name {
			continue
		}
		if tagged, err := namedImageTag(other); err != nil || tagged.String() != other ||
			repository != "" && tagged.Name() != repository {
			continue
		}
		got, err := s.node.imageStore.Get(storeCtx, &images.GetImageRequest{Name: other})
		if status.Code(err) == codes.NotFound {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("read image tag: %w", err)
		}
		otherTarget := got.GetImage().GetTarget()
		if record != nil && otherTarget.GetDigest() == record.GetTarget().GetDigest() {
			return true, nil
		}
		if runs, err := s.node.runsOf(storeCtx, otherTarget); err != nil {
			return false, err
		} else if runs == id {
			return true, nil
		}
	}
	return false, nil
}

// imageInUseConflict is dockerd's refusal (its containerd image store's, as
// docker 29 answers) of an rmi of the last tag of an image container holds:
// 409, the forced rmi untags only.
func imageInUseConflict(shown, container, image string) error {
	return fail(http.StatusConflict, fmt.Sprintf("conflict: unable to delete %s (must be forced) - container %s is using its referenced image %s",
		shown, shortImageID(container), shortImageID(image)))
}

func shortImageID(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	return id[:min(len(id), 12)]
}
