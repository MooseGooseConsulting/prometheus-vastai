FROM --platform=$BUILDPLATFORM golang:1.26-trixie@sha256:b2c8c53becd3d01a624909c470eb30447fd04bbdd6785b24dfc6ec9842f73045 AS build-stage

ARG TARGETOS
ARG TARGETARCH

WORKDIR /usr/local/go/src/build

COPY go.mod go.sum ./
RUN go mod download

COPY src/* ./
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -ldflags='-s -w' -o /usr/local/bin/vastai_exporter .

FROM gcr.io/distroless/static-debian13:latest

COPY --from=build-stage /usr/local/bin/vastai_exporter /usr/local/bin/

ENTRYPOINT ["/usr/local/bin/vastai_exporter"]
EXPOSE 8622