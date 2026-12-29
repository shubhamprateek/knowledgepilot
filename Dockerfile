FROM golang:1.25-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/knowledgepilot .
FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates poppler-utils && rm -rf /var/lib/apt/lists/* && groupadd -g 10001 kp && useradd -r -u 10001 -g kp kp
COPY --from=build /out/knowledgepilot /usr/local/bin/knowledgepilot
USER 10001
ENTRYPOINT ["/usr/local/bin/knowledgepilot"]
