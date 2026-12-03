FROM golang:1.22-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY . .
RUN go mod tidy && CGO_ENABLED=0 GOFLAGS="-trimpath" go build -o /tenant-admin-api .

FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata wireguard-tools
COPY --from=build /tenant-admin-api /tenant-admin-api
ENV LISTEN_ADDR=:8088
EXPOSE 8088
ENTRYPOINT ["/tenant-admin-api"]
