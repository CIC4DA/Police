# Builds police in a Go image, then copies the static binary alone onto a
# distroless base that has CA certificates but no shell or package manager.

FROM golang:1.26 AS build
WORKDIR /src

# The modules get a layer of their own, so a change to the code reuses it.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
# Declared after the download, so a new version reuses the cached modules.
ARG VERSION=dev
# CGO_ENABLED=0 links the binary statically, as the base has no C library.
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/police ./cmd/police

FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /out/police /police
# Restated by number, so Kubernetes' runAsNonRoot can check it even if the base changes.
USER 65532:65532
EXPOSE 8080
# Exec form makes police PID 1, so the SIGTERM of docker stop reaches it.
ENTRYPOINT ["/police"]
CMD ["serve"]
