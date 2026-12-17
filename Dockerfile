# The router, with the worker for every kind of execute machine.
FROM --platform=$BUILDPLATFORM golang:1.27 AS build
ARG TARGETOS TARGETARCH VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN make workers VERSION=$VERSION && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags "-s -w -X main.version=$VERSION" -o bin/htc-llm-router ./cmd/htc-llm-router

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /src/bin/htc-llm-router /usr/bin/htc-llm-router
COPY --from=build /src/bin/htc-llm-worker-* /usr/libexec/htc-llm-router/
ENV CONDOR_CONFIG=/etc/htc-llm-router/condor_config
USER 65532:65532
ENTRYPOINT ["/usr/bin/htc-llm-router"]
