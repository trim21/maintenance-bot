FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /out/maintenance-bot .

FROM gcr.io/distroless/static-debian12
COPY --from=build /out/maintenance-bot /maintenance-bot
VOLUME /data
EXPOSE 8080
ENTRYPOINT ["/maintenance-bot"]
