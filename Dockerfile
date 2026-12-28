# syntax=docker/dockerfile:1@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183
FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build

WORKDIR /build
COPY go.mod go.sum LICENSE ./
RUN go mod download && go mod verify
# The licenses of the code in the binary ask for their text to come with it.
RUN install -Dm644 LICENSE /out/licenses/headsync && \
    install -Dm644 /usr/local/go/LICENSE /out/licenses/go && \
    install -Dm644 /go/pkg/mod/github.com/tailscale/hujson@*/LICENSE /out/licenses/hujson && \
    install -Dm644 /go/pkg/mod/golang.org/x/crypto/x509roots/fallback@*/LICENSE /out/licenses/fallback

COPY cmd ./cmd
COPY internal ./internal
ARG TARGETOS TARGETARCH REVISION
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -buildvcs=false -ldflags="-s -w -buildid= -X main.revision=$REVISION" -o /out/headsync ./cmd/headsync

FROM scratch AS runtime

COPY --link --from=build /out/headsync /headsync
COPY --link --from=build /out/licenses /licenses

USER 65534:65534

HEALTHCHECK --interval=1m --timeout=5s --start-period=2m --start-interval=2s \
    CMD ["/headsync", "healthcheck"]

ENTRYPOINT ["/headsync"]
