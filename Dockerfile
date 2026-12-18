# syntax=docker/dockerfile:1
ARG GO_IMAGE=golang:1.26.12-bookworm
ARG RUN_IMAGE=gcr.io/distroless/static-debian12:nonroot
FROM ${GO_IMAGE} AS build
WORKDIR /src
ARG LOCK_REQUIRED=false
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
COPY go.mod ./
COPY . .
# Initial developer build resolves exact direct pins. Release CI refuses an absent/uncommitted lock.
RUN --mount=type=cache,target=/go/pkg/mod if [ "$LOCK_REQUIRED" = "true" ]; then test -s go.sum && cp go.mod /tmp/go.mod.before && cp go.sum /tmp/go.sum.before && go mod tidy && cmp go.mod /tmp/go.mod.before && cmp go.sum /tmp/go.sum.before; else go mod tidy; fi && go mod verify
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
 go build -trimpath -buildvcs=false -ldflags="-s -w" -o /out/api ./cmd/api && \
 go build -trimpath -buildvcs=false -ldflags="-s -w" -o /out/worker ./cmd/worker && \
 go build -trimpath -buildvcs=false -ldflags="-s -w" -o /out/migrate ./cmd/migrate && \
 go build -trimpath -buildvcs=false -ldflags="-s -w" -o /out/merchant ./cmd/merchant && \
 go build -trimpath -buildvcs=false -ldflags="-s -w" -o /out/seed ./cmd/seed
FROM ${RUN_IMAGE}
COPY --from=build /out/api /app/api
COPY --from=build /out/worker /app/worker
COPY --from=build /out/migrate /app/migrate
COPY --from=build /out/merchant /app/merchant
COPY --from=build /out/seed /app/seed
USER 65532:65532
EXPOSE 8080 9090
ENTRYPOINT ["/app/api"]
