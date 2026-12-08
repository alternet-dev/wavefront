class WavefrontBundle < Formula
  desc "Build and maintain versioned layers in a wavefront edge-proxy bundle"
  homepage "https://github.com/alternet-dev/wavefront"
  version "0.5.0"
  license any_of: ["MIT", "Apache-2.0"]

  on_macos do
    depends_on arch: :arm64
    depends_on "go" => :build
    url "https://github.com/alternet-dev/wavefront.git",
        tag: "v0.5.0",
        revision: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
  end

  on_linux do
    on_intel do
      url "https://github.com/alternet-dev/wavefront/releases/download/v0.5.0/wavefront-bundle-v0.5.0-x86_64-unknown-linux-gnu.tar.gz"
      sha256 "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
    end
    on_arm do
      url "https://github.com/alternet-dev/wavefront/releases/download/v0.5.0/wavefront-bundle-v0.5.0-aarch64-unknown-linux-gnu.tar.gz"
      sha256 "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
    end
  end

  def install
    if OS.mac?
      ENV["CGO_ENABLED"] = "0"
      system "go", "build", *std_go_args(output: bin/"wavefront-bundle"), "./cmd/wavefront-bundle"
    else
      bin.install "wavefront-bundle"
    end
    doc.install "README.md", "LICENSE-MIT", "LICENSE-APACHE"
  end

  test do
    # wavefront-bundle is a subcommand CLI; a bare invocation prints usage
    # and exits 2.
    output = shell_output("#{bin}/wavefront-bundle 2>&1", 2)
    assert_match(/usage: wavefront-bundle/, output)
  end
end
