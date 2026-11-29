package main

import (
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
	defer s.mu.Unlock()
	if c.removed || c.Phase == "removing" {
		return fail(http.StatusConflict, "cannot rename container "+c.ID[:min(12, len(c.ID))]+": it is being removed")
	}
	if c.Name == name {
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
			return fail(http.StatusConflict, fmt.Sprintf("Error when allocating new name: Conflict. The container name %q is already in use by another job's container. %s", "/"+name, ownNamesAdvice))
		}
		return fail(http.StatusConflict, fmt.Sprintf("Error when allocating new name: Conflict. The container name %q is already in use by container %q. You have to remove (or rename) that container to be able to reuse that name.", "/"+name, other.ID))
	}
	old := c.Name
	// The names a running container answers to on its networks follow it:
	// they are published at its start and withdrawn at its exit (or when its
	// bridge retires first) under c.Name, so they move with the record.
	live := c.Phase == "running" && (c.bridge == nil || !c.bridge.retiring)
	if live {
		s.publishDockerBridgeNames(c, false)
	}
	c.Name = name
	err := c.save()
	if err != nil {
		c.Name = old
	}
	if live {
		s.publishDockerBridgeNames(c, true)
	}
	if err != nil {
		return fmt.Errorf("rename container: %w", err)
	}
	s.containerEvent(c, "rename", map[string]string{"oldName": "/" + old})
	w.WriteHeader(http.StatusNoContent)
	return nil
}
