FROM golang:1.26-alpine AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/ai-terminal ./cmd/server

FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata
WORKDIR /app
COPY --from=build /out/ai-terminal /app/ai-terminal
ENV AT_DATA_DIR=/data \
    AT_LISTEN_ADDR=:8080 \
    AT_SANDBOX_WORKSPACE=/data/workspace \
    AT_RUNTIME_DIR=/data/runtime
VOLUME ["/data"]
EXPOSE 8080
ENTRYPOINT ["/app/ai-terminal"]
