package conformance

// Stage 1, PR 3: images and containers as files (save, load, import,
// export, commit, history) through the engine's API.

func init() {
	cases = append(cases, artifacts...)
}

const whyImportHint = "the Micropod engine does not import a filesystem tarball (its answer is docker's error); " +
	"Micropod's command adds one line saying so and that `docker load` loads a saved image"

const whyLegacyBuilder = "docker without its buildx plugin warns on stderr that its legacy builder is deprecated; " +
	"Micropod's builds always go through the engine's BuildKit"

var artifacts = []Case{
	fake("artifacts",
		exact("save", "-o", "{HOME}/busybox.tar", "busybox:1.36.1"),
		exact("save", "busybox:1.36.1", "alpine:3.19"),
		exact("save", "nosuch:1"),
		exact("save"),
		exact("save", "--platform", "linux/amd64", "busybox:1.36.1"),
		exact("save", "--platform", "nope/x/y/z", "busybox:1.36.1"),
		exact("rmi", "busybox:1.36.1"),
		exact("load", "-i", "{HOME}/busybox.tar"),
		exact("load", "-q", "-i", "{HOME}/busybox.tar"),
		exact("images", "busybox"),
		exact("load", "-i", "{HOME}/nosuch.tar"),
		exact("load", "extra"),
		exact("load", "--platform", "linux/amd64", "-i", "{HOME}/busybox.tar"),
		exact("image", "save", "-o", "{HOME}/again.tar", "busybox:1.36.1"),
		exact("image", "load", "-i", "{HOME}/again.tar"),
		step(Stdout, whyImportHint, "import", "{HOME}/busybox.tar", "imported:1"),
		exact("import", "{HOME}/nosuch.tar"),
		exact("import"),
		exact("export", "web"),
		exact("export", "-o", "{HOME}/web.tar", "web"),
		exact("export", "nosuch"),
		exact("export", ""),
		exact("export", "a", "b"),
		exact("container", "export", "-o", "{HOME}/web2.tar", "web"),
		exact("commit", "web", "snap:1"),
		exact("commit", "-m", "a message", "-a", "Someone <s@example.com>", "-c", "LABEL x=y", "--no-pause", "web", "snap:2"),
		exact("commit", "web"),
		exact("commit", "--pause=false", "--no-pause", "web"),
		exact("commit", "--pause=false", "web", "snap:3"),
		exact("commit", "web", "snap@sha256:0000000000000000000000000000000000000000000000000000000000000000"),
		exact("commit", "nosuch"),
		exact("commit", "web", "Bad:Name"),
		exact("container", "commit", "web", "snap:4"),
		exact("images", "snap"),
		exact("history", "busybox:1.36.1"),
		exact("history", "--no-trunc", "busybox:1.36.1"),
		exact("history", "-q", "busybox:1.36.1"),
		exact("history", "-H=false", "busybox:1.36.1"),
		exact("history", "--format", "json", "busybox:1.36.1"),
		exact("history", "--format", "{{.ID}}|{{.CreatedBy}}|{{.Size}}|{{.Comment}}", "busybox:1.36.1"),
		exact("history", "--format", "table {{.ID}}\t{{.CreatedSince}}", "busybox:1.36.1"),
		exact("history", "nosuch:1"),
		exact("history", "--platform", "linux/amd64", "busybox:1.36.1"),
		exact("image", "history", "-q", "alpine:3.19"),
	),
	fake("builder",
		step(Stdout, whyLegacyBuilder, "builder", "prune", "-f"),
		in("n\n", step(Stdout, whyLegacyBuilder, "builder", "prune")),
		in("y\n", step(Stdout, whyLegacyBuilder, "builder", "prune", "-a")),
		step(Stdout, whyLegacyBuilder, "builder", "prune", "-f", "-a", "--filter", "until=24h", "--keep-storage", "1gb"),
		step(Stdout, whyLegacyBuilder, "builder", "prune", "-f", "--filter", "bogus"),
		step(Stdout, whyLegacyBuilder, "builder", "prune", "extra"),
		step(Stdout, whyLegacyBuilder, "builder"),
	),
	moby(fake("artifacts-dockerd",
		exact("save", "-o", "{HOME}/busybox.tar", "busybox:1.36.1"),
		exact("import", "{HOME}/busybox.tar", "imported:1"),
		exact("import", "-m", "msg", "-c", "CMD [\"sh\"]", "{HOME}/busybox.tar"),
		exact("import", "https://example.invalid/rootfs.tar", "fromurl"),
		in("not a tar", exact("import", "-", "fromstdin:1")),
		exact("image", "import", "{HOME}/busybox.tar", "imported:2"),
		exact("images", "imported"),
	)),
}
