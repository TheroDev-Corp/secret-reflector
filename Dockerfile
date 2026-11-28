ARG BUILDPLATFORM
FROM --platform=$BUILDPLATFORM golang:1.27.4 AS build
ARG TARGETOS TARGETARCH VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
    -ldflags="-s -w -X main.version=${VERSION}" -o /out/secret-reflector ./cmd/secret-reflector

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/secret-reflector /secret-reflector
USER 65532:65532
ENTRYPOINT ["/secret-reflector"]
