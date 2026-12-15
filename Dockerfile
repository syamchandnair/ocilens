# The UI is plain embedded JS/CSS (internal/server/web): no Node stage needed.
FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /stowage ./cmd/stowage

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /stowage /stowage
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/stowage"]
CMD ["--config=/etc/stowage/config.yaml"]
