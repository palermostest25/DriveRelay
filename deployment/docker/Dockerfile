# syntax=docker/dockerfile:1
FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/driverelay-server ./services/server && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w" -o /out/driverelay ./cli/driverelay

RUN mkdir /data

FROM rclone/rclone:1.68 AS rclone

# The server needs no privileges and no kernel modules: the USB device is emulated in userspace.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/driverelay-server /usr/local/bin/driverelay-server
COPY --from=build /out/driverelay /usr/local/bin/driverelay
COPY --from=rclone /usr/local/bin/rclone /usr/local/bin/rclone
# /data must exist and be owned by the nonroot user, otherwise a fresh named volume is root-owned
# and the server cannot write its database.
COPY --from=build --chown=65532:65532 /data /data
ENV DRIVERELAY_DATA=/data
VOLUME /data
EXPOSE 8080 3242
ENTRYPOINT ["/usr/local/bin/driverelay-server"]
