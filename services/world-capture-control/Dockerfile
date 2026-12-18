FROM golang:1.26.5-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY internal/operatorcontrol ./internal/operatorcontrol
COPY services/world-capture-control ./services/world-capture-control
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /out/control ./services/world-capture-control

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/control /control
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/control"]
