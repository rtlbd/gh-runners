FROM golang:1.27.4-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN go vet ./... && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/dashboard .

# The docker CLI and compose plugin are needed for Scale / Cleanup / Update, which run the
# stack's own ./run.sh; bash and curl are what run.sh itself uses.
FROM docker:29-cli
# Marks the images of this stack: ./run.sh cleanup removes old ones and never touches others.
LABEL io.gh-runners.image=dashboard
RUN apk upgrade --no-cache && apk add --no-cache bash curl coreutils
COPY --from=build /out/dashboard /app/dashboard
ENV LISTEN=:8090 DATA_DIR=/data
EXPOSE 8090
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s CMD wget -qO- http://127.0.0.1:8090/healthz >/dev/null || exit 1
ENTRYPOINT ["/app/dashboard"]
CMD ["serve"]
