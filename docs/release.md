# Release

Pushing a tag such as `v0.1.0` starts `.github/workflows/release.yml`. A version is complete once it has a GitHub release;
after a failure the image can be in the registries without a chart.

**When only the job `provenance / final` is red**, `gh run rerun --failed` fails again: the job that does the work,
`provenance / generator`, reports success even when its steps failed. Rerun that one; the later steps follow by themselves:

    gh run view <run> --json jobs --jq '.jobs[] | select(.name == "provenance / generator") | .databaseId'
    gh run rerun --job <id>

## Check a download

Image and chart are signed with [cosign](https://github.com/sigstore/cosign) in all versions after 0.1.0. For the chart, put
`ghcr.io/ezintz/charts/contabo-cloud-controller-manager` in place of the image:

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
