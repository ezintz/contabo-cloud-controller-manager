# syntax=docker/dockerfile:1

# Go compiles for the other processor by itself, so nothing is emulated.
FROM --platform=$BUILDPLATFORM golang:1.27.5 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY api api
COPY cmd cmd
COPY internal internal
ARG TARGETOS TARGETARCH VERSION=v0.0.0-dev COMMIT=unknown
# No build tags: a power backend for tests has one and must not get in here.
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
    -ldflags "-s -w -X k8s.io/component-base/version.gitVersion=$VERSION -X k8s.io/component-base/version.gitCommit=$COMMIT" \
    -o /contabo-cloud-controller-manager ./cmd/contabo-cloud-controller-manager

# Certificates and a user, but no shell.
FROM gcr.io/distroless/static-debian13:nonroot
LABEL org.opencontainers.image.source=https://github.com/ezintz/contabo-cloud-controller-manager \
      org.opencontainers.image.licenses=MPL-2.0
COPY --from=build /contabo-cloud-controller-manager /contabo-cloud-controller-manager
USER 65532:65532
ENTRYPOINT ["/contabo-cloud-controller-manager"]
