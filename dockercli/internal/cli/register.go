package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

// topLevel is a served top-level command by name; nil when not served.
func (c *CLI) topLevel(name string) *cobra.Command {
	switch name {
	case "version":
		return c.versionCommand()
	case "info":
		return c.infoCommand()
	case "context":
		return c.contextCommand()
	case "run":
		return c.runCommand("run")
	case "create":
		return c.createCommand("create")
	case "start":
		return c.startCommand("start")
	case "stop":
		return c.stopCommand("stop", false)
	case "restart":
		return c.stopCommand("restart", true)
	case "kill":
		return c.killCommand("kill")
	case "rm":
		return c.rmCommand("rm")
	case "ps":
		return c.psCommand("ps")
	case "logs":
		return c.logsCommand("logs")
	case "exec":
		return c.execCommand("exec")
	case "inspect":
		return c.inspectCommand()
	case "wait":
		return c.waitCommand("wait")
	case "cp":
		return c.cpCommand("cp")
	case "pull":
		return c.pullCommand("pull")
	case "images":
		return c.imagesCommand("images")
	case "rmi":
		return c.rmiCommand("rmi")
	case "tag":
		return c.tagCommand("tag")
	case "events":
		return c.eventsCommand("events")
	case "stats":
		return c.statsCommand("stats")
	case "port":
		return c.portCommand("port")
	case "top":
		return c.topCommand("top")
	case "rename":
		return c.renameCommand("rename")
	case "pause":
		return c.pauseCommand("pause", "pause", "Pause all processes within one or more containers")
	case "unpause":
		return c.pauseCommand("unpause", "unpause", "Unpause all processes within one or more containers")
	case "diff":
		return c.diffCommand("diff")
	case "attach":
		return c.attachCommand("attach")
	case "build":
		return c.buildCommand("build")
	case "buildx":
		return c.buildxCommand()
	case "compose":
		return c.composeCommand()
	case "builder":
		return c.group("builder", "Manage builds", c.buildCommand("build"), c.builderPruneCommand())
	case "save":
		return c.saveCommand("save")
	case "load":
		return c.loadCommand("load")
	case "import":
		return c.importCommand("import")
	case "export":
		return c.exportCommand("export")
	case "commit":
		return c.commitCommand("commit")
	case "history":
		return c.historyCommand("history")
	case "login":
		return c.loginCommand()
	case "logout":
		return c.logoutCommand()
	case "push":
		return c.pushCommand("push")
	case "search":
		return c.searchCommand()
	case "container":
		return c.group("container", "Manage containers",
			c.attachCommand("attach"),
			c.commitCommand("commit"),
			c.cpCommand("cp"), c.createCommand("create"), c.diffCommand("diff"), c.execCommand("exec"),
			c.exportCommand("export"),
			c.killCommand("kill"), c.logsCommand("logs"),
			c.pauseCommand("pause", "pause", "Pause all processes within one or more containers"),
			c.portCommand("port"), c.renameCommand("rename"), c.stopCommand("restart", true),
			alias(c.rmCommand("rm"), "remove"), c.runCommand("run"), c.startCommand("start"), c.statsCommand("stats"),
			c.stopCommand("stop", false), c.topCommand("top"),
			c.pauseCommand("unpause", "unpause", "Unpause all processes within one or more containers"),
			c.subStub("container", "update", "Update configuration of one or more containers"),
			c.waitCommand("wait"), alias(c.psCommand("ls"), "ps", "list"), c.containerInspectCommand(),
			c.containerPruneCommand())
	case "image":
		return c.group("image", "Manage images",
			c.buildCommand("build"),
			c.historyCommand("history"),
			c.importCommand("import"),
			c.imageInspectCommand(),
			c.loadCommand("load"),
			alias(c.imagesCommand("ls"), "list"), c.imagePruneCommand(), c.pullCommand("pull"),
			c.pushCommand("push"),
			alias(c.rmiCommand("rm"), "remove", "rmi"),
			c.saveCommand("save"),
			c.tagCommand("tag"))
	case "volume":
		return c.group("volume", "Manage volumes",
			c.volumeCreateCommand(), c.volumeInspectCommand(), c.volumeLsCommand(), c.volumePruneCommand(),
			c.volumeRmCommand())
	case "network":
		return c.group("network", "Manage networks",
			c.networkConnectCommand(), c.networkCreateCommand(), c.networkDisconnectCommand(),
			c.networkInspectCommand(), c.networkLsCommand(), c.networkPruneCommand(), c.networkRmCommand())
	case "system":
		return c.group("system", "Manage Docker",
			c.systemDfCommand(), c.eventsCommand("events"), c.infoCommand(), c.systemPruneCommand())
	}
	return nil
}

// alias adds aliases.
func alias(cmd *cobra.Command, names ...string) *cobra.Command {
	cmd.Aliases = append(cmd.Aliases, names...)
	return cmd
}

// group is a management command: help without a subcommand, docker's
// unknown-command error for one it does not have.
func (c *CLI) group(name, short string, subs ...*cobra.Command) *cobra.Command {
	use := name
	if name == "volume" {
		use += " COMMAND" // docker's volume group says so; the others do not
	}
	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SetOut(c.streams.Err)
			cmd.HelpFunc()(cmd, args)
			return nil
		},
	}
	cmd.AddCommand(subs...)
	return cmd
}

// subStub is a group's subcommand this program does not serve yet.
func (c *CLI) subStub(group, name, short string) *cobra.Command {
	return &cobra.Command{
		Use:                name,
		Short:              short + " (not served yet)",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return &StatusError{Status: fmt.Sprintf("micropod docker: `docker %s %s` is not supported yet; Micropod's docker serves: %s (%s)",
				group, name, strings.Join(servedNames(), ", "), DocsURL), Code: exitFailure}
		},
	}
}

// docker's commands do not print [flags] in their usage lines.
func noFlagsInUseLine(cmd *cobra.Command) {
	cmd.DisableFlagsInUseLine = true
	for _, sub := range cmd.Commands() {
		noFlagsInUseLine(sub)
	}
}
