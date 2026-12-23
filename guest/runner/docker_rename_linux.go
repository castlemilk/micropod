package main

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// renameContainer is POST /containers/{id}/rename?name=NEW, as dockerd
// answers it: 204 once the record holds the new name. Compose renames on
// every recreate (it creates the replacement under a temporary name, removes
// the old container and renames the new one into its place), so a second
// `docker compose up` of a changed service needs it.
//
// Names are the machine's: a name another job's container holds is a
// conflict here as at create, said without naming that container (a buildx
// builder's name is its own socket's, as at create). A running
// container answers to its new name on its networks at once (the engine's
// DNS), and no longer to its old one.
func (s *dockerEngine) renameContainer(w http.ResponseWriter, r *http.Request, c *dockerContainer) error {
	name := strings.TrimPrefix(r.URL.Query().Get("name"), "/")
	if name == "" {
		return fail(http.StatusBadRequest, "Neither old nor new names may be empty")
	}
	if !dockerName.MatchString(name) {
		return fail(http.StatusBadRequest, fmt.Sprintf("Invalid container name (%s), only [a-zA-Z0-9][a-zA-Z0-9_.-] are allowed", name))
	}
	// A builder stand-in keeps buildx's name (standInCreate made it one only
	// under buildxBuilderPrefix). That name is its socket's, and the
	// machine's socket finds a job's builder by its ID alone (lookup); any
	// other name is the machine's, which a builder of another socket could
	// take too (builderOfAnotherSocket) and the machine's socket would
	// answer 404 for.
	if c.StandIn == standInBuildkitd && (!strings.HasPrefix(name, buildxBuilderPrefix) || len(name) == len(buildxBuilderPrefix)) {
		return fail(http.StatusBadRequest, fmt.Sprintf("a buildx builder keeps buildx's name: rename it to another %s<name>, not %s", buildxBuilderPrefix, name))
	}
	viewer := viewerOf(r.Context())
	s.mu.Lock()
	if c.removed || c.Phase == "removing" {
		s.mu.Unlock()
		return fail(http.StatusConflict, "cannot rename container "+c.ID[:min(12, len(c.ID))]+": it is being removed")
	}
	s.mu.Unlock()
	release, err := s.lockContainerLifecycle(r.Context(), c)
	if err != nil {
		var api apiError
		if errors.As(err, &api) && api.code == http.StatusNotFound {
			return fail(http.StatusConflict, "cannot rename container "+c.ID[:min(12, len(c.ID))]+": it is being removed")
		}
		return err
	}
	if release != nil {
		defer release()
	}
	c.saveMu.Lock()
	defer c.saveMu.Unlock()
	s.mu.Lock()
	if c.removed || c.Phase == "removing" {
		s.mu.Unlock()
		return fail(http.StatusConflict, "cannot rename container "+c.ID[:min(12, len(c.ID))]+": it is being removed")
	}
	if c.Name == name {
		s.mu.Unlock()
		return fail(http.StatusBadRequest, "Renaming a container with the same name as its current name")
	}
	for _, other := range s.containers {
		// A buildx builder's name is its socket's, as at create
		// (builderOfAnotherSocket): another socket's builder of that name
		// leaves it free to a builder.
		if other == c || other.Name != name || builderOfAnotherSocket(c.StandIn, c.CreatedBy, other) {
			continue
		}
		if !seesContainer(viewer, other) {
			s.mu.Unlock()
			return fail(http.StatusConflict, fmt.Sprintf("Error when allocating new name: Conflict. The container name %q is already in use by another job's container. %s", "/"+name, ownNamesAdvice))
		}
		otherID := other.ID
		s.mu.Unlock()
		return fail(http.StatusConflict, fmt.Sprintf("Error when allocating new name: Conflict. The container name %q is already in use by container %q. You have to remove (or rename) that container to be able to reuse that name.", "/"+name, otherID))
	}
	old := c.Name
	// Reserve the new name under s.mu, persist off s.mu while c.saveMu keeps
	// the container's record and bridge state stable, then publish DNS names
	// and the rename event once durable.
	s.unindexContainerNameLocked(c, old)
	c.Name = name
	s.indexContainerNameLocked(c)
	snap, dir := c.dockerRecord.cloneForSave(), c.dir()
	s.mu.Unlock()
	err = snap.saveIn(dir)
	s.mu.Lock()
	if err != nil {
		s.unindexContainerNameLocked(c, name)
		c.Name = old
		s.indexContainerNameLocked(c)
		s.mu.Unlock()
		return fmt.Errorf("rename container: %w", err)
	}
	// The names a running container answers to on its networks follow it:
	// they are published at its start and withdrawn at its exit (or when its
	// bridge retires first) under c.Name, so they move with the record.
	if c.Phase == "running" && (c.bridge == nil || !c.bridge.retiring) {
		c.Name = old
		s.publishDockerBridgeNames(c, false)
		c.Name = name
		s.publishDockerBridgeNames(c, true)
	}
	s.containerEvent(c, "rename", map[string]string{"oldName": "/" + old})
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
	return nil
}
