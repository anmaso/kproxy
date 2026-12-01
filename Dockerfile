# Kproxy control plane image.
# Build on the host platform and cross-compile, so multi-arch builds
# (docker buildx, podman --platform) do not run Go under QEMU emulation.
FROM --platform=$BUILDPLATFORM golang:1.24 AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/kproxy ./cmd/kproxy

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/kproxy /kproxy
EXPOSE 8080
USER 65532:65532
ENTRYPOINT ["/kproxy"]
