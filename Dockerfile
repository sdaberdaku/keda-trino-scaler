FROM --platform=$BUILDPLATFORM golang:1.27 AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w" -o /keda-trino-scaler .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /keda-trino-scaler /keda-trino-scaler
USER 65532:65532
EXPOSE 9090
ENTRYPOINT ["/keda-trino-scaler"]
