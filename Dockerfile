FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go centroids.csv ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/cachyos-redirector .

FROM gcr.io/distroless/static:nonroot
COPY --from=build /out/cachyos-redirector /cachyos-redirector
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/cachyos-redirector"]
CMD ["-config", "/etc/cachyos-redirector/config.yaml"]
