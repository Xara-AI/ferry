# syntax=docker/dockerfile:1
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/ferry ./cmd/ferry

# ferry shells out to git, so the runtime image needs it. The image ships no
# project toolchains (php, composer, node...): a project whose build commands
# need one means extending this image or running ferry on a bare host.
FROM alpine:3.20
RUN apk add --no-cache ca-certificates git openssh-client
COPY --from=build /out/ferry /usr/local/bin/ferry

ENV FERRY_DATA_DIR=/data
VOLUME ["/data"]
EXPOSE 8090

ENTRYPOINT ["ferry"]
CMD ["serve"]
