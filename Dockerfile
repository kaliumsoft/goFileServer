FROM golang:1.27.5-alpine AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
ARG VERSION=dev
ARG COMMIT=
RUN BUILD_DATE=$(date -u +%Y-%m-%dT%H:%M:%SZ) && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.buildDate=${BUILD_DATE}" -o /ncclone ./cmd/ncclone \
    && mkdir -p /runtime/data /runtime/tmp \
    && chmod 1777 /runtime/tmp

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /ncclone /usr/local/bin/ncclone
COPY --from=build --chown=65532:65532 /runtime/ /
COPY LICENSE /usr/share/licenses/ncclone/LICENSE

USER 65532:65532
WORKDIR /
EXPOSE 8080
VOLUME ["/data"]
ENTRYPOINT ["/usr/local/bin/ncclone"]
CMD ["server", "start"]
