# Releasing Pseudonom

A release starts from a passing main commit. Release tags use stable Go module
versions such as `v0.1.0`. The first release is source-only. The optional
binary workflow currently packages Linux amd64.

## Prepare a draft

1. Choose the exact commit at the tip of main and verify its CI result. Review
   changes to workflows, the Go toolchain and modules, pinned actions, database
   image digests, and the CI Python wheel and vulnerability checker versions.
2. As a repository administrator, create the version tag at that commit and push
   just that tag. Go module proxies can serve a public tag as soon as it is
   pushed, even while the GitHub release is a draft. Create tags only for
   versions ready for source distribution.
3. In **Actions → Prepare release → Run workflow**, select **main**, enter the
   tag, and clear **rehearsal**. Leave **binaries** unchecked for source-only.
   Dispatch while main is still at the tagged commit. The workflow checks the
   tag and tests that exact revision before it creates the draft.
4. Review the draft notes, including the version-pinned install command and any
   compatibility or privacy changes. For a binary release, inspect the archive
   and checksum file and verify the attestation. Publish the reviewed draft in
   GitHub Releases. Published versions are immutable. Ship fixes under a new
   tag and publish a security advisory for vulnerabilities in released versions.

To exercise the workflow before tagging, keep **rehearsal** checked. Select
**binaries** to build and smoke-test the archive. A rehearsal produces only
temporary workflow artifacts. Release builds use fresh GitHub-hosted runners,
and the draft job accepts artifacts only from its own workflow run.

## Verify a download

With a current GitHub CLI, substitute the tag and archive you downloaded:

```bash
repo=NerfBlasters/pseudonom
tag=v0.1.0
archive="pseudonom-${tag}-linux-amd64.tar.gz"
gh release verify "$tag" -R "$repo"
gh release verify-asset "$tag" "$archive" -R "$repo"
commit=$(gh api "repos/$repo/commits/$tag" --jq .sha)
gh attestation verify "$archive" -R "$repo" --source-digest "$commit" \
  --signer-workflow "$repo/.github/workflows/release.yml" --deny-self-hosted-runners
```

## Public launch

Enable GitHub private vulnerability reporting in repository security settings
and confirm the form linked in [SECURITY.md](../SECURITY.md) opens. Add the
release maintainer as a required reviewer on the **release** environment when
the plan supports it. Confirm the main and version-tag rulesets and release
immutability are still active. Each maintainer should enroll a passkey or
hardware security key and store recovery codes privately.
