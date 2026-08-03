# Single static binary, no runtime dependencies, no writable layer.
FROM golang:1.26-alpine AS build

WORKDIR /src

# Dependencies first, so a source-only change does not re-download them.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/clipbridge .

# distroless/static: no shell, no package manager, nothing to pivot to. The
# frontend is embedded in the binary, so there is nothing else to copy.
FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=build /out/clipbridge /clipbridge

USER nonroot:nonroot
EXPOSE 8080

ENTRYPOINT ["/clipbridge"]
