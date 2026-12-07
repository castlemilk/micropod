package cli

import (
	"strings"

	"github.com/spf13/cobra"
)

// readOnly classifies every command by what it can do to the engine it
// talks to: true for one that cannot change or remove anything there (it
// lists, inspects, reads logs or events, or talks to no engine at all),
// false for every other. Only a read-only command is sent to the Micropod
// engine in place of a configured endpoint that is not answering
// (endpoint.Decide); any other fails as docker fails, so that `rm -f`,
// `rmi`, a prune or a run never lands on an engine nobody addressed (on a
// rig, the shared CI engine). Keys are command paths without "docker ". A
// command missing from here counts as one that changes things, and
// TestEveryCommandIsClassified fails until it is added.
var readOnly = map[string]bool{
	// Talk to no engine, or only read it.
	"version": true, "info": true, "events": true, "inspect": true, "search": true,
	"ps": true, "logs": true, "stats": true, "top": true, "port": true, "diff": true, "wait": true,
	"images": true, "history": true,
	"container": true, "container ls": true, "container inspect": true, "container logs": true,
	"container stats": true, "container top": true, "container port": true, "container diff": true,
	"container wait": true,
	"image":          true, "image ls": true, "image inspect": true, "image history": true,
	"volume": true, "volume ls": true, "volume inspect": true,
	"network": true, "network ls": true, "network inspect": true,
	"system": true, "system df": true, "system events": true, "system info": true,
	"context": true, "context create": true, "context export": true, "context import": true,
	"context inspect": true, "context ls": true, "context rm": true, "context show": true,
	"context update": true, "context use": true,
	"logout": true,

	// Change or remove what they act on (attach forwards input and signals;
	// login sends a password to the engine), or write an artifact from it:
	// save and export from an engine nobody addressed would write the wrong
	// image's or container's contents, which is worse than an error.
	"save": false, "export": false, "image save": false, "container export": false,
	"run": false, "create": false, "start": false, "stop": false, "restart": false, "kill": false,
	"rm": false, "pause": false, "unpause": false, "rename": false, "update": false, "attach": false,
	"exec": false, "cp": false, "commit": false, "pull": false, "push": false, "rmi": false, "tag": false,
	"build": false, "import": false, "load": false, "login": false,
	"container attach": false, "container commit": false, "container cp": false, "container create": false,
	"container exec": false, "container kill": false, "container pause": false, "container prune": false,
	"container rename": false, "container restart": false, "container rm": false, "container run": false,
	"container start": false, "container stop": false, "container unpause": false, "container update": false,
	"image build": false, "image import": false, "image load": false, "image prune": false,
	"image pull": false, "image push": false, "image rm": false, "image tag": false,
	"volume create": false, "volume prune": false, "volume rm": false,
	"network connect": false, "network create": false, "network disconnect": false, "network prune": false,
	"network rm":   false,
	"system prune": false,

	// Not served, or refused: classified as changing things.
	"builder": true, "buildx": true,
	"builder build": false, "builder prune": false,
	"buildx build": false, "buildx prune": false, "buildx create": false, "buildx rm": false, "buildx stop": false,
	"buildx bake": false, "buildx du": true, "buildx imagetools": true,
	"buildx imagetools inspect": true, "buildx imagetools create": false, "buildx history": true,
	"buildx version": true, "buildx ls": true, "buildx inspect": true, "buildx use": true, "compose": false, "checkpoint": false, "manifest": false,
	"plugin": false, "trust": false, "config": false, "node": false, "secret": false, "service": false,
	"stack": false, "swarm": false,

	// docker compose: what reads a project's state, and what changes it
	// (only the addressed project's containers, networks and volumes, but
	// on whichever engine it reaches). bridge runs a container to convert.
	"compose config": true, "compose version": true, "compose ls": true, "compose ps": true,
	"compose logs": true, "compose images": true, "compose top": true, "compose port": true,
	"compose events": true, "compose volumes": true, "compose stats": true, "compose wait": true,
	"compose up": false, "compose down": false, "compose rm": false, "compose kill": false,
	"compose stop": false, "compose start": false, "compose restart": false, "compose pause": false,
	"compose unpause": false, "compose create": false, "compose run": false, "compose exec": false,
	"compose build": false, "compose pull": false, "compose push": false, "compose cp": false,
	"compose commit": false, "compose export": false, "compose scale": false, "compose watch": false,
	"compose publish": false, "compose bridge": false, "compose attach": false,
}

// commandPath is cmd's path without "docker ".
func commandPath(cmd *cobra.Command) string {
	return strings.TrimPrefix(cmd.CommandPath(), "docker ")
}

// isReadOnly reports whether cmd cannot change or remove anything on an
// engine; false for a command readOnly does not classify.
func isReadOnly(cmd *cobra.Command) bool { return readOnly[commandPath(cmd)] }
