# typed: false
# frozen_string_literal: true
#
# Reference shape for the wavefront-bundle CLI formula published to the
# alternet-dev Homebrew tap. The .github/workflows/release.yml `update-tap`
# job generates the real per-tag formula via
# `scripts/release/render-homebrew-formula.sh`, which produces this exact
# structure with the release version, tagged Git revision, and Linux
# checksums from the GitHub Release artifacts. This file is the committed
# audit reference; the rendered file at the tap is the binding artifact.
#
# Scope: the CLI binary `wavefront-bundle` only. The proxy server
# (`cmd/wavefront`) is distributed exclusively as the multi-arch container
# image at ghcr.io/alternet-dev/wavefront (see issue #73).

class WavefrontBundle < Formula
  desc "Build and maintain versioned layers in a wavefront edge-proxy bundle"
  homepage "https://github.com/alternet-dev/wavefront"
  version "0.0.0"
  license any_of: ["MIT", "Apache-2.0"]

  on_macos do
    url "https://github.com/alternet-dev/wavefront.git",
        tag:      "v0.0.0",
        revision: "0000000000000000000000000000000000000000"
    depends_on "go" => :build
  end

  on_linux do
    on_intel do
      url "https://github.com/alternet-dev/wavefront/releases/download/v0.0.0/wavefront-bundle-v0.0.0-x86_64-unknown-linux-gnu.tar.gz"
      sha256 "0000000000000000000000000000000000000000000000000000000000000000"
    end
    on_arm do
      url "https://github.com/alternet-dev/wavefront/releases/download/v0.0.0/wavefront-bundle-v0.0.0-aarch64-unknown-linux-gnu.tar.gz"
      sha256 "0000000000000000000000000000000000000000000000000000000000000000"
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
