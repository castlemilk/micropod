package cli

// command is one docker command and whether this program serves it.
type command struct {
	name  string
	short string
	group string
	// refused is a permanent refusal's reason; "" while it is only not
	// served yet.
	refused string
	// served is a command this program implements (registered elsewhere).
	served bool
	// plugin is a docker CLI plugin's command (buildx, compose) that
	// this program will serve itself.
	plugin bool
	// partial is a command registered and run, but not yet listed as
	// served (--micropod-serves): its gates have not all passed.
	partial bool
}

const (
	groupCommon     = "Common Commands"
	groupManagement = "Management Commands"
	groupSwarm      = "Swarm Commands"
	groupOther      = "Commands"
)

const noSwarm = "Micropod engines run no swarm"

// commands is docker 29's command tree, in its help's order.
var commands = []command{
	{name: "run", short: "Create and run a new container from an image", group: groupCommon, served: true},
	{name: "exec", short: "Execute a command in a running container", group: groupCommon, served: true},
	{name: "ps", short: "List containers", group: groupCommon, served: true},
	{name: "build", short: "Build an image from a Dockerfile", group: groupCommon, served: true},
	{name: "pull", short: "Download an image from a registry", group: groupCommon, served: true},
	{name: "push", short: "Upload an image to a registry", group: groupCommon, served: true},
	{name: "images", short: "List images", group: groupCommon, served: true},
	{name: "login", short: "Authenticate to a registry", group: groupCommon, served: true},
	{name: "logout", short: "Log out from a registry", group: groupCommon, served: true},
	{name: "search", short: "Search Docker Hub for images", group: groupCommon, served: true},
	{name: "version", short: "Show the Docker version information", group: groupCommon, served: true},
	{name: "info", short: "Display system-wide information", group: groupCommon, served: true},

	{name: "builder", short: "Manage builds", group: groupManagement, served: true},
	{name: "buildx", short: "Docker Buildx", group: groupManagement, plugin: true, served: true},
	{name: "checkpoint", short: "Manage checkpoints", group: groupManagement,
		refused: "Micropod engines do not checkpoint containers"},
	{name: "compose", short: "Docker Compose", group: groupManagement, plugin: true, partial: true},
	{name: "container", short: "Manage containers", group: groupManagement, served: true},
	{name: "context", short: "Manage contexts", group: groupManagement, served: true},
	{name: "image", short: "Manage images", group: groupManagement, served: true},
	{name: "manifest", short: "Manage Docker image manifests and manifest lists", group: groupManagement},
	{name: "network", short: "Manage networks", group: groupManagement, served: true},
	{name: "plugin", short: "Manage plugins", group: groupManagement, refused: "Micropod engines run no plugins"},
	{name: "system", short: "Manage Docker", group: groupManagement, served: true},
	{name: "trust", short: "Manage trust on Docker images", group: groupManagement,
		refused: "content trust (Notary v1) is not available"},
	{name: "volume", short: "Manage volumes", group: groupManagement, served: true},

	{name: "config", short: "Manage Swarm configs", group: groupSwarm, refused: noSwarm},
	{name: "node", short: "Manage Swarm nodes", group: groupSwarm, refused: noSwarm},
	{name: "secret", short: "Manage Swarm secrets", group: groupSwarm, refused: noSwarm},
	{name: "service", short: "Manage Swarm services", group: groupSwarm, refused: noSwarm},
	{name: "stack", short: "Manage Swarm stacks", group: groupSwarm, refused: noSwarm},
	{name: "swarm", short: "Manage Swarm", group: groupSwarm, refused: noSwarm},

	{name: "attach", short: "Attach local standard input, output, and error streams to a running container", group: groupOther, served: true},
	{name: "commit", short: "Create a new image from a container's changes", group: groupOther, served: true},
	{name: "cp", short: "Copy files/folders between a container and the local filesystem", group: groupOther, served: true},
	{name: "create", short: "Create a new container", group: groupOther, served: true},
	{name: "diff", short: "Inspect changes to files or directories on a container's filesystem", group: groupOther, served: true},
	{name: "events", short: "Get real time events from the server", group: groupOther, served: true},
	{name: "export", short: "Export a container's filesystem as a tar archive", group: groupOther, served: true},
	{name: "history", short: "Show the history of an image", group: groupOther, served: true},
	{name: "import", short: "Import the contents from a tarball to create a filesystem image", group: groupOther, served: true},
	{name: "inspect", short: "Return low-level information on Docker objects", group: groupOther, served: true},
	{name: "kill", short: "Kill one or more running containers", group: groupOther, served: true},
	{name: "load", short: "Load an image from a tar archive or STDIN", group: groupOther, served: true},
	{name: "logs", short: "Fetch the logs of a container", group: groupOther, served: true},
	{name: "pause", short: "Pause all processes within one or more containers", group: groupOther, served: true},
	{name: "port", short: "List port mappings or a specific mapping for the container", group: groupOther, served: true},
	{name: "rename", short: "Rename a container", group: groupOther, served: true},
	{name: "restart", short: "Restart one or more containers", group: groupOther, served: true},
	{name: "rm", short: "Remove one or more containers", group: groupOther, served: true},
	{name: "rmi", short: "Remove one or more images", group: groupOther, served: true},
	{name: "save", short: "Save one or more images to a tar archive (streamed to STDOUT by default)", group: groupOther, served: true},
	{name: "start", short: "Start one or more stopped containers", group: groupOther, served: true},
	{name: "stats", short: "Display a live stream of container(s) resource usage statistics", group: groupOther, served: true},
	{name: "stop", short: "Stop one or more running containers", group: groupOther, served: true},
	{name: "tag", short: "Create a tag TARGET_IMAGE that refers to SOURCE_IMAGE", group: groupOther, served: true},
	{name: "top", short: "Display the running processes of a container", group: groupOther, served: true},
	{name: "unpause", short: "Unpause all processes within one or more containers", group: groupOther, served: true},
	{name: "update", short: "Update configuration of one or more containers", group: groupOther},
	{name: "wait", short: "Block until one or more containers stop, then print their exit codes", group: groupOther, served: true},
}

// runUsage is `docker run`'s usage line, which its failures repeat.
const runUsage = "run [OPTIONS] IMAGE [COMMAND] [ARG...]"
