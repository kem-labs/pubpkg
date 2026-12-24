# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH
ARG VERSION=dev
ARG COMMIT=
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags "-s -w \
        -X github.com/kem-labs/pubpkg/internal/version.Version=$VERSION \
        -X github.com/kem-labs/pubpkg/internal/version.Commit=$COMMIT" \
      -o /out/pubpkg ./cmd/pubpkg
# The runtime image has no shell, so the data directory is prepared here.
RUN mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/pubpkg /usr/local/bin/pubpkg
COPY --from=build --chown=nonroot:nonroot /out/data /data
ENV PUBPKG_DATABASE_PATH=/data/pubpkg.db \
    PUBPKG_STORAGE_PATH=/data/blobs
VOLUME /data
EXPOSE 4000
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/pubpkg"]
CMD ["serve"]
