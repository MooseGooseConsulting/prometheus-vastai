FROM --platform=$BUILDPLATFORM golang:1.26-trixie AS build-stage

ARG TARGETOS
ARG TARGETARCH

WORKDIR /usr/local/go/src/build

COPY go.mod go.sum ./
RUN go mod download

COPY src/* ./
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -ldflags='-s -w' -o /usr/local/bin/vastai_exporter .

FROM gcr.io/distroless/static-debian13:latest@sha256:4c2cd1dee442c9a99924a378c7c126fac8fef14771579ef567c3f2bdd7a5122a

COPY --from=build-stage /usr/local/bin/vastai_exporter /usr/local/bin/

ENTRYPOINT ["/usr/local/bin/vastai_exporter"]
EXPOSE 8622