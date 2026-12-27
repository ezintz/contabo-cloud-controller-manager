# Release

Pushing a tag such as `v0.1.0` starts `.github/workflows/release.yml`. Each step waits for the one before:

1. Everything CI checks: tests, lint, the generated client, the chart, and that the image builds and starts.
2. The image goes into `ghcr.io/ezintz/contabo-cloud-controller-manager` and
   `docker.io/ezintz/contabo-cloud-controller-manager`, signed with cosign under the identity of the workflow.
3. The image on ghcr.io gets its SLSA provenance.
4. The chart goes into `ghcr.io/ezintz/charts`, signed in the same way, and the GitHub release is published.
5. The description on Docker Hub is set.

A tag that already has a GitHub release is refused at step 2, so that "Re-run all jobs" cannot replace what was released.

So a version with a chart and a GitHub release is complete. If step 3 fails, the image is in the registries without either.
For Docker Hub it needs the repository variable `DOCKERHUB_USERNAME` and the secret `DOCKERHUB_ACCESS_TOKEN`.

**When the provenance fails**, only the job `provenance / final` is red. The one that does the work,
`provenance / generator`, reports success even when its steps failed, so `gh run rerun --failed` does not repeat it
and fails again. Rerun it by its own id; the later steps follow by themselves:

    gh run view <run> --json jobs --jq '.jobs[] | select(.name == "provenance / generator") | .databaseId'
    gh run rerun --job <id>

To check that what you downloaded was built by that workflow, from the tag you
expect, with [cosign](https://github.com/sigstore/cosign) (releases after 0.1.0;
for the chart, put `ghcr.io/ezintz/charts/contabo-cloud-controller-manager` in
place of the image):

    VERSION=0.2.0
    cosign verify \
      --certificate-identity "https://github.com/ezintz/contabo-cloud-controller-manager/.github/workflows/release.yml@refs/tags/v$VERSION" \
      --certificate-oidc-issuer https://token.actions.githubusercontent.com \
      "ghcr.io/ezintz/contabo-cloud-controller-manager:$VERSION"

From 0.1.2 on, the image on ghcr.io also has SLSA level 3 provenance, which
[slsa-verifier](https://github.com/slsa-framework/slsa-verifier) checks by digest:

    VERSION=0.2.0
    IMAGE=ghcr.io/ezintz/contabo-cloud-controller-manager
    DIGEST=$(docker buildx imagetools inspect "$IMAGE:$VERSION" --format '{{.Manifest.Digest}}')
    slsa-verifier verify-image "$IMAGE@$DIGEST" \
      --source-uri github.com/ezintz/contabo-cloud-controller-manager --source-tag "v$VERSION"
