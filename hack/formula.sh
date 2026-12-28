#!/bin/bash
# Prints the Homebrew formula of a release, for Formula/kubesilicon.rb in a tap.
# Usage: hack/formula.sh <vX.Y.Z> <sha256 of the tarball>
set -euo pipefail
tag=${1:?usage: hack/formula.sh <tag> <sha256>}
sha=${2:?usage: hack/formula.sh <tag> <sha256>}
repo=https://github.com/Matheus-Thurler/KubeSilicon
cat <<RB
# frozen_string_literal: true

# Installs the kubesilicond daemon and the kubesilicon client.
class Kubesilicon < Formula
  desc "Linux VMs and Apple GPU jobs on a Mac, declared as Kubernetes objects"
  homepage "$repo"
  url "$repo/releases/download/$tag/kubesilicon-$tag-darwin-arm64.tar.gz"
  sha256 "$sha"
  license "Apache-2.0"

  depends_on arch: :arm64
  depends_on :macos
  depends_on "qemu" # qemu-img converts the VM images
  depends_on "uv" # the Python environment of a SiliconJob

  def install
    bin.install "kubesilicond", "kubesilicon"
  end

  def caveats
    <<~EOS
      Add the SiliconVM and SiliconJob types to your cluster, then start the daemon:
        kubectl --context CONTEXT apply -f $repo/releases/download/$tag/crds.yaml
        kubesilicond -context CONTEXT
    EOS
  end

  test do
    assert_match "$tag", shell_output("#{bin}/kubesilicond -version")
  end
end
RB
