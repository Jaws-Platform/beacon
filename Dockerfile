# The controller is one static Go executable on a base with CA roots and no
# shell or interpreter. With a vendor directory (`go mod vendor`) the build
# needs no network.
FROM --platform=$BUILDPLATFORM golang:1.26.10@sha256:cfa27959837144bf4649802ba38e59daffd0dd2a7994aa83daaf113285b0f551 AS build

ARG TARGETOS TARGETARCH
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH GOFLAGS=-buildvcs=false \
    go build -trimpath -ldflags="-s -w" -o /out/beacon ./cmd/beacon \
    # Release Tooling's task definition probes the container with
    # `python -c "import socket; ..."`. The executable answers that one probe
    # under this name (cmd/beacon); there is no Python in the image.
    && ln -s beacon /out/python

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

COPY --from=build /out/ /usr/local/bin/
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/beacon"]
