# One static binary. The agent needs nothing else: no shell, no package
# manager, and nothing it could be talked into running. (`shell` below has more.)
#
#   docker run -v ./examples:/etc/odin:ro -v odin:/data IMAGE run --profile NAME
#
# The profiles are read from /etc/odin/profiles, and everything the agent
# writes goes to /data.
FROM --platform=$BUILDPLATFORM golang:1.25-alpine AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
      go build -trimpath -tags timetzdata -ldflags "-s -w" -o /out/usr/bin/odin ./cmd/odin
# The certificates of the build image, a /tmp for SQLite, and an owner for /data.
RUN mkdir -p /out/etc/ssl/certs /out/etc/odin /out/tmp /out/data \
 && cp /etc/ssl/certs/ca-certificates.crt /out/etc/ssl/certs/ \
 && chmod 1777 /out/tmp && chown 65532:65532 /out/data && chmod 0700 /out/data

# For a profile with the `shell` toolset: the same binary, and what an agent looks at
# a system with. The container is the boundary then, so give it a network policy and
# nothing it could change. Built with --target shell.
FROM alpine:3.23 AS shell
RUN apk add --no-cache ca-certificates curl jq postgresql16-client tzdata
COPY --from=build /out/usr/bin/odin /usr/bin/odin
COPY --from=build --chown=65532:65532 --chmod=0700 /out/data /data
ENV ODIN_ROOT=/etc/odin ODIN_DATA=/data HOME=/data
USER 65532:65532
ENTRYPOINT ["/usr/bin/odin"]
CMD ["--help"]

FROM scratch
COPY --from=build /out/ /
ENV ODIN_ROOT=/etc/odin ODIN_DATA=/data HOME=/data
USER 65532:65532
ENTRYPOINT ["/usr/bin/odin"]
CMD ["--help"]
