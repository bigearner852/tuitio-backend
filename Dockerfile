FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /out/tuitio-api ./cmd/api

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/tuitio-api /usr/local/bin/tuitio-api
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["tuitio-api"]
