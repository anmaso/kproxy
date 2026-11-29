# Imagen del control plane de Kproxy.
FROM golang:1.24 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/kproxy ./cmd/kproxy

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/kproxy /kproxy
EXPOSE 8080
USER 65532:65532
ENTRYPOINT ["/kproxy"]
