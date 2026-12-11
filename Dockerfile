FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /streamwarden ./cmd/streamwarden

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /streamwarden /streamwarden
COPY policies /policies
ENTRYPOINT ["/streamwarden"]
