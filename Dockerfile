# driftline: a long-exposure photograph of one wandering thought.
#
# Pure static Go binary, no cgo, and the knowledge graph plus the whole frontend
# are embedded at compile time -- so the runtime image carries nothing but the
# binary. There is no tesseract-style apt layer here, no config to mount, and no
# outbound network calls at runtime: the exposure is a pure function of the graph
# and the clock, so a restart changes nothing a visitor can see.
FROM golang:1.26-alpine AS build

WORKDIR /src
COPY go.mod ./
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o /driftline .

# scratch: the binary is static and self-contained. Nothing to patch, no shell to
# poke at, no layer to carry around.
FROM scratch

COPY --from=build /driftline /driftline

ENV PORT=8080
EXPOSE 8080
USER 65534:65534
ENTRYPOINT ["/driftline"]