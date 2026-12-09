# Build a partir da raiz do repositório: docker build -f go/Dockerfile .
FROM golang:1.26 AS build
WORKDIR /src
COPY go/go.mod go/go.sum ./
RUN go mod download
COPY go/ .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/hub ./cmd/hub

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/hub /hub
COPY contract /contract
ENV CONTRACT_DIR=/contract PORT=8002
EXPOSE 8002
ENTRYPOINT ["/hub"]
