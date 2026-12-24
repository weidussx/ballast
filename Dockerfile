# Self-contained image build. Dockerfile.prebuilt packages cross-compiled
# binaries; both files keep the same pinned runtime stage.
#
# The builder runs on the build platform and cross-compiles for TARGETARCH, so
# a multi-arch build needs no emulation.
#
# Modules use GOPROXY (the public proxy by default). Keep the Go version here
# aligned with go.mod and the developer tool versions in the Makefile.

FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS builder

ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY} \
    GOWORK=off \
    GOTOOLCHAIN=local \
    CGO_ENABLED=0

WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY cmd/ cmd/
COPY internal/ internal/

ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=unknown
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build \
      -trimpath \
      -buildvcs=false \
      -ldflags "-s -w -X github.com/weidussx/ballast/internal/version.Version=${VERSION} -X github.com/weidussx/ballast/internal/version.Commit=${COMMIT}" \
      -o /out/ballast \
      ./cmd/ballast

# Runtime stage: identical to Dockerfile.prebuilt (pinned by multi-arch index
# digest; bump both files together).
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

ARG VERSION=dev
ARG COMMIT=unknown

LABEL org.opencontainers.image.title="ballast" \
      org.opencontainers.image.description="Keeps a floor of On-Demand Pods per Deployment on mixed Spot/On-Demand clusters" \
      org.opencontainers.image.source="https://github.com/weidussx/ballast" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${COMMIT}" \
      org.opencontainers.image.base.name="gcr.io/distroless/static-debian13:nonroot"

COPY --from=builder /out/ballast /ballast

USER 65532:65532
ENTRYPOINT ["/ballast"]
