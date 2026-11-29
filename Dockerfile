ARG BUILDPLATFORM
FROM --platform=$BUILDPLATFORM golang:1.27.4 AS build
ARG TARGETOS TARGETARCH VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
    -ldflags="-s -w -X main.version=${VERSION}" -o /out/secret-reflector ./cmd/secret-reflector

# Static binary only: no shell, no libc, no CA bundle. In-cluster access uses the mounted
# ServiceAccount token and CA, so nothing else is needed.
FROM scratch
COPY --from=build --chown=65534:65534 /out/secret-reflector /secret-reflector
# nobody:nogroup
USER 65534:65534
ENTRYPOINT ["/secret-reflector"]
