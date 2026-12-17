# Atlas demo: the search server plus the prebuilt demo index (data/demo-site).
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/atlas ./cmd/atlas

FROM alpine:3.21
RUN adduser -D -H atlas
COPY --from=build /out/atlas /usr/local/bin/atlas
COPY --chown=atlas data/demo-site /srv/site
USER atlas
EXPOSE 8080
# Render (and most hosts) provide $PORT; bind all interfaces inside the container.
CMD ["sh", "-c", "exec atlas -site /srv/site -addr 0.0.0.0:${PORT:-8080}"]
