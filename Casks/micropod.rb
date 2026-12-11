cask "micropod" do
  version "0.22.0"
  sha256 "1a82896aec5cfab9fcc7daab4b52e39c0e918534e8f3c7bf496f06b397a4aed4"

  url "https://github.com/castlemilk/micropod/releases/download/v#{version}/Micropod.dmg"
  name "Micropod"
  desc "Native Apple Silicon Hypervisor.framework container engine, Linux VMs, and micro-VM sandboxes"
  homepage "https://castlemilk.github.io/micropod/"

  livecheck do
    url :url
    strategy :github_latest
  end

  auto_updates true
  depends_on arch: :arm64
  depends_on macos: ">= :tahoe"

  app "Micropod.app"
  binary "#{appdir}/Micropod.app/Contents/MacOS/micropod-cli", target: "micropod"
  binary "#{appdir}/Micropod.app/Contents/MacOS/MicropodMCP", target: "micropod-mcp"

  zap trash: [
    "~/Library/Application Support/Micropod",
    "~/Library/Caches/com.micropod.app",
    "~/Library/Preferences/com.micropod.app.plist",
    "~/.micropod",
  ]

  caveats <<~EOS
    Launch Micropod.app or run `micropod setup` to initialize the shared HVF Linux engine
    and wire `docker` / `docker compose` / BuildKit automatically.
  EOS
end
